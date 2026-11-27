package k8s_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/execution"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/adapters/gatewayclient"
	httpsrv "github.com/lorelum/agent-platform/internal/adapters/httpapi"
	k8s "github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	storage "github.com/lorelum/agent-platform/internal/adapters/sqlite"
	execenv "github.com/lorelum/agent-platform/internal/execution/environment"
	"github.com/lorelum/agent-platform/internal/execution/protocol"
	"github.com/lorelum/agent-platform/internal/execution/service"
	"github.com/lorelum/agent-platform/internal/gateway"
	config "github.com/lorelum/agent-platform/internal/settings"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"
)

type execFixture struct {
	dbPath                                                     string
	logs                                                       bytes.Buffer
	svc                                                        *service.Service
	db                                                         *storage.Store
	files                                                      *service.FileStore
	kube                                                       *fake.Clientset
	e                                                          execution.Execution
	auth                                                       atomic.Pointer[gateway.ExecAuth]
	registrations, revocations, stops, inputs, collects, dones atomic.Int64
	rejectRegistration, mismatch                               atomic.Bool
	lostReply                                                  bool
	adminURL, adminToken                                       string
}

// Cache a closed, empty migrated database. Each execution fixture gets a
// private writable copy; restart tests reopen that copy with its live data.
var executionDBFixture = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "agent-platform-execution-fixture-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "cp.db")
	db, err := storage.Open(context.Background(), path)
	if err != nil {
		return nil, err
	}
	if err := db.Close(); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
})

func newExecFixture(t *testing.T) *execFixture {
	t.Helper()
	f := &execFixture{kube: fake.NewClientset()}
	f.auth.Store(gateway.NewExecAuth(nil))
	f.dbPath = filepath.Join(t.TempDir(), "cp.db")
	initialDB, err := executionDBFixture()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.dbPath, initialDB, 0600); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(t.Context(), f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	f.db = db
	t.Cleanup(func() { db.Close() })
	files, err := service.OpenFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.files = files
	t.Cleanup(func() { files.Close() })
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	f.adminToken = hex.EncodeToString(random)
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+f.adminToken {
			w.WriteHeader(401)
			return
		}
		w.Header().Set(gateway.InstanceIDHeader, f.auth.Load().InstanceID())
		if r.URL.Path == "/admin/config" {
			w.Write([]byte("{}"))
			return
		}
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/executions/"), "/authorization")
		switch r.Method {
		case "PUT":
			f.registrations.Add(1)
			if f.rejectRegistration.Load() {
				w.WriteHeader(503)
				return
			}
			var in gateway.ExecAuthorization
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				w.WriteHeader(400)
				return
			}
			record, recordErr := f.db.ExecutionByID(r.Context(), id)
			if recordErr != nil || !record.CreationStarted || record.TokenSHA256 != in.TokenSHA256 {
				w.WriteHeader(500)
				return
			}
			for _, a := range f.kube.Actions() {
				if a.GetVerb() == "create" {
					obj := a.(kt.CreateAction).GetObject().(metav1.Object)
					if obj.GetLabels()["execution-id"] == id {
						w.WriteHeader(500)
						return
					}
				}
			}
			if err := f.auth.Load().Register(id, in); err != nil {
				w.WriteHeader(409)
				return
			}
			json.NewEncoder(w).Encode(gateway.ExecRegistrationView{ExecutionID: id, InstanceID: f.auth.Load().InstanceID()})
		case "DELETE":
			f.revocations.Add(1)
			f.auth.Load().Revoke(id)
			json.NewEncoder(w).Encode(gateway.ExecRegistrationView{ExecutionID: id, InstanceID: f.auth.Load().InstanceID(), Revoked: true})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(admin.Close)
	f.adminURL = admin.URL
	f.kube.PrependReactor("create", "*", func(a kt.Action) (bool, runtime.Object, error) {
		obj := a.(kt.CreateAction).GetObject()
		switch o := obj.(type) {
		case *corev1.Pod:
			o.UID = types.UID("pod-" + o.Name)
		case *corev1.Secret:
			o.UID = types.UID("secret-" + o.Name)
		}
		if a.GetResource().Resource == "pods" && f.lostReply {
			if err := f.kube.Tracker().Create(a.GetResource(), obj, a.GetNamespace()); err != nil {
				return true, nil, err
			}
			return true, nil, errors.New("create reply lost")
		}
		return false, nil, nil
	})
	f.svc = service.New(db, files, execenv.New(db, nil, nil, "agent-admission", nil), slog.New(slog.NewTextHandler(&f.logs, nil)))
	client, err := gatewayclient.NewHTTPClient(admin.URL, f.adminToken, nil)
	if err != nil {
		t.Fatal(err)
	}
	cp := "ghcr.io/example/cp@sha256:" + strings.Repeat("a", 64)
	if err := f.svc.SetOrchestration(k8s.NewExecutionTestClient(f.kube), client, cp); err != nil {
		t.Fatal(err)
	}
	f.e = execution.Execution{ID: "exe-one", CallerID: "bench", IdempotencyKey: "one", RequestHash: "hash", EnvironmentName: "env", EnvironmentImage: "ghcr.io/example/env@sha256:" + strings.Repeat("b", 64), RuntimeImage: "ghcr.io/example/rt@sha256:" + strings.Repeat("c", 64), CPImage: cp, Protocols: []string{"responses"}, Models: []string{"model"}, MaxRequests: 10, MaxConcurrent: 1, CreatedAt: execution.FormatTime(time.Now()), ReservedArtifact: service.ReservedArtifactBytes, Call: execution.ExecutionCall{Protocol: "responses", Model: "model", PromptFile: "inputs/prompt", TimeoutSeconds: 120}}
	if _, _, err := db.AcceptExecution(t.Context(), f.e, execution.ExecutionAdmission{MaxActive: 4, CapacityBytes: service.StorageCapacityBytes}); err != nil {
		t.Fatal(err)
	}
	return f
}
func (f *execFixture) reconcile(t *testing.T) {
	t.Helper()
	if err := f.svc.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
}
func (f *execFixture) record(t *testing.T) execution.Execution {
	t.Helper()
	e, err := f.db.GetExecution(t.Context(), "bench", f.e.ID)
	if err != nil {
		t.Fatal(err)
	}
	return e
}
func (f *execFixture) updatePod(t *testing.T, status corev1.PodStatus) {
	t.Helper()
	p, err := f.kube.CoreV1().Pods(k8s.ExecutionNamespace).Get(t.Context(), "ap-"+f.e.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	p.Status = status
	if _, err := f.kube.CoreV1().Pods(k8s.ExecutionNamespace).UpdateStatus(t.Context(), p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}
func (f *execFixture) protocolServers(t *testing.T) {
	t.Helper()
	secret, err := f.kube.CoreV1().Secrets(k8s.ExecutionNamespace).Get(t.Context(), "ap-"+f.e.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	bundle := []byte("bounded artifact")
	server := &protocol.Server{Key: secret.Data["key"], Routes: map[string]protocol.Route{
		protocol.PathInputs: {MaxBody: protocol.DefaultMaxBundleBytes, Handle: func(*http.Request, []byte) protocol.Result {
			f.inputs.Add(1)
			return protocol.JSONResult(200, protocol.InputsResponse{})
		}},
		protocol.PathStop: {MaxBody: 1, Handle: func(*http.Request, []byte) protocol.Result {
			f.stops.Add(1)
			return protocol.JSONResult(200, protocol.StopResponse{})
		}},
		protocol.PathCollect: {MaxBody: 1, Handle: func(*http.Request, []byte) protocol.Result {
			f.collects.Add(1)
			sha := protocol.BodyHash(bundle)
			if f.mismatch.Load() {
				sha = protocol.BodyHash([]byte("other"))
			}
			return protocol.JSONResult(200, protocol.CollectResponse{BundleSHA256: sha, BundleBytes: int64(len(bundle))})
		}},
		protocol.PathBundle: {MaxBody: 1, Handle: func(*http.Request, []byte) protocol.Result { return protocol.Result{Status: 200, Body: bundle} }},
		protocol.PathDone: {MaxBody: 1, Handle: func(*http.Request, []byte) protocol.Result {
			f.dones.Add(1)
			return protocol.JSONResult(200, struct{}{})
		}},
	}}
	for _, port := range []int{9000, 9001} {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			t.Fatal(err)
		}
		hs := &http.Server{Handler: server}
		go hs.Serve(ln)
		t.Cleanup(func() { hs.Close() })
	}
}
func terminalStatus(reason string, exit, signal int32) corev1.PodStatus {
	return corev1.PodStatus{PodIP: "127.0.0.1", Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "task", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: reason, ExitCode: exit, Signal: signal, FinishedAt: metav1.Now()}}}}}
}
func (f *execFixture) assertClean(t *testing.T) {
	t.Helper()
	if _, err := f.kube.CoreV1().Pods(k8s.ExecutionNamespace).Get(t.Context(), "ap-"+f.e.ID, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("Pod not cleaned: %v", err)
	}
	if _, err := f.kube.CoreV1().Secrets(k8s.ExecutionNamespace).Get(t.Context(), "ap-"+f.e.ID, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("Secret not cleaned: %v", err)
	}
	if f.revocations.Load() == 0 || !f.record(t).ResourcesCleaned {
		t.Fatal("revocation/cleanup not recorded")
	}
}
func TestExecutionRegistrationFailureNeverCreatesPod(t *testing.T) {
	f := newExecFixture(t)
	f.rejectRegistration.Store(true)
	f.reconcile(t)
	if e := f.record(t); e.Termination == nil || e.Termination.Reason != "authorization_lost" {
		t.Fatalf("outcome: %+v", e)
	}
	for _, a := range f.kube.Actions() {
		if a.GetVerb() == "create" {
			t.Fatal("resource created after registration failure")
		}
	}
	f.assertClean(t)
}
func TestExecutionCollectKubeletFactsAndCancelRace(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		exit, signal int32
		cancel       bool
	}{{"nonzero", "Error", 7, 0, false}, {"oom", "OOMKilled", 137, 9, false}, {"natural completion wins", "Completed", 0, 0, true}, {"CP stop", "Error", 137, 9, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newExecFixture(t)
			f.reconcile(t)
			f.protocolServers(t)
			if tc.cancel {
				if _, err := f.svc.Cancel(t.Context(), "bench", f.e.ID); err != nil {
					t.Fatal(err)
				}
			}
			f.updatePod(t, terminalStatus(tc.reason, tc.exit, tc.signal))
			f.reconcile(t)
			e := f.record(t)
			if e.Termination == nil || e.Termination.Source != "kubelet" || *e.Termination.ExitCode != int(tc.exit) || e.Termination.OOM != (tc.reason == "OOMKilled") || e.Artifact.State != execution.ArtifactAvailable {
				t.Fatalf("facts: %+v", e)
			}
			if f.collects.Load() != 1 || f.dones.Load() != 1 {
				t.Fatalf("collect/done: %d/%d", f.collects.Load(), f.dones.Load())
			}
			f.assertClean(t)
		})
	}
}
func TestExecutionStopAcknowledgementIsNotTermination(t *testing.T) {
	f := newExecFixture(t)
	f.reconcile(t)
	f.protocolServers(t)
	f.updatePod(t, corev1.PodStatus{PodIP: "127.0.0.1", Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "task", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()}}}}})
	if _, err := f.svc.Cancel(t.Context(), "bench", f.e.ID); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	if f.stops.Load() != 1 || f.record(t).Termination != nil || f.collects.Load() != 0 {
		t.Fatal("stop acknowledgement sealed a fact")
	}
	f.updatePod(t, terminalStatus("Error", 137, 9))
	f.reconcile(t)
	f.assertClean(t)
}
func TestExecutionAuthorizationLossDoesNotReregister(t *testing.T) {
	f := newExecFixture(t)
	f.reconcile(t)
	f.protocolServers(t)
	f.updatePod(t, corev1.PodStatus{PodIP: "127.0.0.1", ContainerStatuses: []corev1.ContainerStatus{{Name: "task", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}})
	f.auth.Store(gateway.NewExecAuth(nil))
	f.reconcile(t)
	if f.registrations.Load() != 1 || f.stops.Load() != 1 || f.record(t).Termination.Reason != "authorization_lost" {
		t.Fatal("authorization recovery reran/re-signed")
	}
	f.assertClean(t)
}
func TestExecutionLostCreateReplyAndRestart(t *testing.T) {
	f := newExecFixture(t)
	f.lostReply = true
	f.reconcile(t)
	saved := f.record(t)
	if saved.PodUID == "" || !saved.CreationStarted {
		t.Fatal("lost create reply not recovered")
	}
	client, err := gatewayclient.NewHTTPClient(f.adminURL, f.adminToken, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := storage.Open(t.Context(), f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	f.db = reopened
	t.Cleanup(func() { reopened.Close() })
	restarted := service.New(f.db, f.files, execenv.New(f.db, nil, nil, "agent-admission", nil), nil)
	if err := restarted.SetOrchestration(k8s.NewExecutionTestClient(f.kube), client, f.e.CPImage); err != nil {
		t.Fatal(err)
	}
	if err := restarted.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.svc = restarted
	f.reconcile(t)
	creates := 0
	for _, a := range f.kube.Actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource == "pods" {
			creates++
		}
	}
	if creates != 1 || f.registrations.Load() != 1 {
		t.Fatalf("restart duplicated execution: creates=%d registrations=%d", creates, f.registrations.Load())
	}
}
func TestExecutionPodLossAndOfflineDeadline(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		t.Run(fmt.Sprint(deadline), func(t *testing.T) {
			f := newExecFixture(t)
			f.reconcile(t)
			if deadline {
				status := terminalStatus("Error", 137, 9)
				status.Phase = corev1.PodFailed
				status.Reason = "DeadlineExceeded"
				status.StartTime = &metav1.Time{Time: time.Now().Add(-200 * time.Second)}
				f.updatePod(t, status)
			} else {
				if err := f.kube.CoreV1().Pods(k8s.ExecutionNamespace).Delete(context.Background(), "ap-"+f.e.ID, metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			f.reconcile(t)
			e := f.record(t)
			want := "pod_lost"
			if deadline {
				want = "deadline_exceeded"
			}
			if e.Termination.Reason != want || e.Artifact.Reason != want || f.registrations.Load() != 1 {
				t.Fatalf("lost/offline: %+v", e)
			}
			f.assertClean(t)
		})
	}
}
func TestExecutionBundleMismatchIsUnavailable(t *testing.T) {
	f := newExecFixture(t)
	f.reconcile(t)
	f.protocolServers(t)
	f.mismatch.Store(true)
	f.updatePod(t, terminalStatus("Completed", 0, 0))
	f.reconcile(t)
	if e := f.record(t); e.Artifact.State != execution.ArtifactUnavailable || e.Artifact.Reason != "collect_failed" || f.dones.Load() != 0 {
		t.Fatalf("mismatch accepted: %+v", e)
	}
	f.assertClean(t)
}
func TestExecutionExpiredBeforeCreate(t *testing.T) {
	f := newExecFixture(t)
	// A separately accepted expired snapshot has never had a creation intent.
	f.e.ID = "exe-expired"
	f.e.IdempotencyKey = "expired"
	f.e.CreatedAt = execution.FormatTime(time.Now().Add(-time.Hour))
	if _, _, err := f.db.AcceptExecution(t.Context(), f.e, execution.ExecutionAdmission{MaxActive: 4, CapacityBytes: service.StorageCapacityBytes}); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	e := f.record(t)
	if e.Termination.Reason != "deadline_exceeded" || e.CreationStarted {
		t.Fatal("expired execution created resources")
	}
	f.assertClean(t)
}

func TestExecutionInputPushAndSecretsStayOutOfRecordAndLogs(t *testing.T) {
	f := newExecFixture(t)
	f.reconcile(t)
	f.protocolServers(t)
	input := []byte("signed input body")
	if _, _, err := f.files.Put(service.KindInput, f.e.ID, bytes.NewReader(input), service.InputArchiveLimit()); err != nil {
		t.Fatal(err)
	}
	f.updatePod(t, corev1.PodStatus{PodIP: "127.0.0.1", InitContainerStatuses: []corev1.ContainerStatus{{Name: "inputs", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}})
	f.reconcile(t)
	if f.inputs.Load() != 1 {
		t.Fatal("input was not pushed")
	}
	secret, err := f.kube.CoreV1().Secrets(k8s.ExecutionNamespace).Get(t.Context(), "ap-"+f.e.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	decodedKey, keyErr := hex.DecodeString(string(secret.Data["key"]))
	if keyErr != nil || len(decodedKey) != 32 || !bytes.Equal(bytes.TrimSpace(secret.Data["key"]), secret.Data["key"]) {
		t.Fatal("key-file trimming can change generated HMAC key")
	}
	record, err := json.Marshal(f.record(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"token", "key"} {
		if bytes.Contains(record, secret.Data[key]) || bytes.Contains(f.logs.Bytes(), secret.Data[key]) {
			t.Fatal("credential leaked")
		}
	}
}
func TestExecutionPersistedIntentWithoutPodNeverCreatesAgain(t *testing.T) {
	f := newExecFixture(t)
	if err := f.db.BeginExecutionCreation(t.Context(), f.e.ID, strings.Repeat("a", 64), f.auth.Load().InstanceID()); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	if f.record(t).Termination.Reason != "pod_lost" || f.registrations.Load() != 0 {
		t.Fatal("ambiguous create intent reran")
	}
	for _, a := range f.kube.Actions() {
		if a.GetVerb() == "create" {
			t.Fatal("recovery created resources")
		}
	}
	f.assertClean(t)
}
func TestExecutionCancelBeforeCreateNeverRegisters(t *testing.T) {
	f := newExecFixture(t)
	if _, err := f.svc.Cancel(t.Context(), "bench", f.e.ID); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	if f.registrations.Load() != 0 || f.record(t).Termination.Reason != "cancelled" {
		t.Fatal("prestart cancel created task")
	}
	f.assertClean(t)
}
func TestExecutionReplacementUIDIsNotDeleted(t *testing.T) {
	f := newExecFixture(t)
	f.reconcile(t)
	p, err := f.kube.CoreV1().Pods(k8s.ExecutionNamespace).Get(t.Context(), "ap-"+f.e.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	p.UID = "replacement"
	if _, err := f.kube.CoreV1().Pods(k8s.ExecutionNamespace).Update(t.Context(), p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	if f.record(t).Termination.Reason != "pod_lost" {
		t.Fatal("UID replacement was adopted")
	}
	if _, err := f.kube.CoreV1().Pods(k8s.ExecutionNamespace).Get(t.Context(), p.Name, metav1.GetOptions{}); err != nil {
		t.Fatal("replacement deleted")
	}
}

func TestExecutionCleanupWaitsForPhysicalPodAbsence(t *testing.T) {
	f := newExecFixture(t)
	f.reconcile(t)
	f.protocolServers(t)
	f.updatePod(t, terminalStatus("Completed", 0, 0))
	held := true
	f.kube.PrependReactor("delete", "pods", func(a kt.Action) (bool, runtime.Object, error) {
		options := a.(kt.DeleteAction).GetDeleteOptions()
		if options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != types.UID("pod-ap-"+f.e.ID) {
			t.Error("deletion lacks exact UID precondition")
		}
		if held {
			p, err := f.kube.Tracker().Get(a.GetResource(), a.GetNamespace(), a.(kt.DeleteAction).GetName())
			if err != nil {
				return true, nil, err
			}
			pod := p.(*corev1.Pod)
			now := metav1.Now()
			pod.DeletionTimestamp = &now
			if err := f.kube.Tracker().Update(a.GetResource(), pod, a.GetNamespace()); err != nil {
				return true, nil, err
			}
			return true, nil, nil
		}
		return false, nil, nil
	})
	f.reconcile(t)
	if f.record(t).ResourcesCleaned {
		t.Fatal("asynchronous delete treated as absence")
	}
	if _, err := f.kube.CoreV1().Secrets(k8s.ExecutionNamespace).Get(t.Context(), "ap-"+f.e.ID, metav1.GetOptions{}); err != nil {
		t.Fatal("Secret deleted before Pod absence")
	}
	held = false
	f.reconcile(t)
	f.assertClean(t)
	if f.collects.Load() != 1 {
		t.Fatal("cleanup repeated artifact collection")
	}
	if f.dones.Load() != 1 {
		t.Fatal("cleanup notified the collector again after Pod deletion began")
	}
}

func TestExecutionOrphanPodIsDiscovered(t *testing.T) {
	f := newExecFixture(t)
	orphan := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ap-exe-orphan", Namespace: k8s.ExecutionNamespace, UID: "orphan", Labels: map[string]string{"app.kubernetes.io/name": "ap-execution", "app.kubernetes.io/part-of": "agent-platform", "execution-id": "exe-orphan"}}}
	if _, err := f.kube.CoreV1().Pods(k8s.ExecutionNamespace).Create(t.Context(), orphan, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	if _, err := f.kube.CoreV1().Pods(k8s.ExecutionNamespace).Get(t.Context(), orphan.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("orphan survives: %v", err)
	}
	if f.revocations.Load() == 0 {
		t.Fatal("orphan authorization not revoked")
	}
}

func TestExecutionLostCreateReplyDoesNotAdoptDriftedPod(t *testing.T) {
	f := newExecFixture(t)
	f.kube.PrependReactor("create", "pods", func(a kt.Action) (bool, runtime.Object, error) {
		p := a.(kt.CreateAction).GetObject().(*corev1.Pod)
		p.UID = "unverified"
		p.Spec.Containers[0].Image = "different-image"
		if err := f.kube.Tracker().Create(a.GetResource(), p, a.GetNamespace()); err != nil {
			return true, nil, err
		}
		return true, nil, errors.New("lost create reply with different object")
	})
	if err := f.svc.Reconcile(t.Context()); !errors.Is(err, environment.ErrConflict) {
		t.Fatalf("drift accepted: %v", err)
	}
	e := f.record(t)
	if e.PodUID != "" || e.ResourcesCleaned || e.Termination.Reason != "create_failed" {
		t.Fatalf("unknown UID was adopted: %+v", e)
	}
}

func TestExecutionOfflineCollectorDeadlineKeepsEarlierTaskFact(t *testing.T) {
	f := newExecFixture(t)
	f.reconcile(t)
	status := terminalStatus("Completed", 0, 0)
	status.Phase = corev1.PodFailed
	status.Reason = "DeadlineExceeded"
	status.StartTime = &metav1.Time{Time: time.Now().Add(-200 * time.Second)}
	status.ContainerStatuses[0].State.Terminated.FinishedAt = metav1.NewTime(time.Now().Add(-100 * time.Second))
	f.updatePod(t, status)
	f.reconcile(t)
	e := f.record(t)
	if e.Termination.Source != "kubelet" || e.Termination.Reason != "exited" || *e.Termination.ExitCode != 0 || e.Artifact.Reason != "deadline_exceeded" {
		t.Fatalf("collector deadline rewrote task fact: %+v", e)
	}
	f.assertClean(t)
}

type executionRegistry struct{ ref string }

func (r executionRegistry) Inspect(context.Context, string) (execenv.Image, error) {
	return execenv.Image{Reference: r.ref, OS: "linux", Architecture: "amd64"}, nil
}

func TestExecutionProductionHTTPRouteAcceptsWhenWired(t *testing.T) {
	f := newExecFixture(t)
	if err := f.db.CreateFrameworkImage(t.Context(), &execenv.FrameworkImage{Framework: "pi", Repository: "ghcr.io/example/pi", Tag: "baseline-v3.0"}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SaveEnvironmentAdmission(t.Context(), execenv.Environment{Name: "env", Image: f.e.EnvironmentImage, Dependencies: []execenv.DependencyMapping{}}, execenv.EnvironmentAdmission{Image: f.e.EnvironmentImage, RuntimeImage: f.e.RuntimeImage, Passed: true}); err != nil {
		t.Fatal(err)
	}
	svc := service.New(f.db, f.files, execenv.New(f.db, executionRegistry{f.e.RuntimeImage}, nil, "agent-admission", []string{"ghcr.io/example/"}), nil)
	client, err := gatewayclient.NewHTTPClient(f.adminURL, f.adminToken, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SetOrchestration(k8s.NewExecutionTestClient(f.kube), client, f.e.CPImage); err != nil {
		t.Fatal(err)
	}
	srv := httpsrv.NewServerWithCreator(&config.Config{ExecutionToken: f.adminToken, ExecutionCallerID: "bench"}, httpsrv.Repositories{
		Containers: f.db, Combinations: f.db, Catalog: f.db, TaskAssets: f.db,
		Skills: f.db, Instructions: f.db, Connections: f.db, Audit: f.db, Health: f.db,
	}, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	srv.SetExecutionService(svc)
	var input bytes.Buffer
	gz := gzip.NewWriter(&input)
	tw := tar.NewWriter(gz)
	prompt := []byte("run bounded task")
	if err := tw.WriteHeader(&tar.Header{Name: "inputs/prompt", Mode: 0644, Size: int64(len(prompt)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(prompt); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	reqJSON, err := json.Marshal(service.Request{ExecutionCall: f.e.Call, Environment: "env", Protocols: f.e.Protocols, Models: f.e.Models, MaxRequests: 10, MaxConcurrent: 1})
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	requestPart, err := mw.CreateFormField("request")
	if err != nil {
		t.Fatal(err)
	}
	requestPart.Write(reqJSON)
	inputPart, err := mw.CreateFormFile("input", "input.tgz")
	if err != nil {
		t.Fatal(err)
	}
	inputPart.Write(input.Bytes())
	mw.Close()
	req := httptest.NewRequest("POST", "/v1/executions", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+f.adminToken)
	req.Header.Set("Idempotency-Key", "wired")
	response := httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, req)
	if response.Code != http.StatusAccepted {
		t.Fatalf("wired route: %d %s", response.Code, response.Body.String())
	}
	e, err := f.db.FindExecutionByKey(t.Context(), "bench", "wired")
	if err != nil {
		t.Fatal(err)
	}
	if e.CPImage != f.e.CPImage || e.Call.PromptFile != "inputs/prompt" {
		t.Fatal("HTTP lost call snapshot")
	}
	if err := svc.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.kube.CoreV1().Pods(k8s.ExecutionNamespace).Get(t.Context(), "ap-"+e.ID, metav1.GetOptions{}); err != nil {
		t.Fatal("accepted task did not create Pod")
	}
}

func TestExecutionRestartConsumesPendingCancelWithoutResigning(t *testing.T) {
	f := newExecFixture(t)
	f.reconcile(t)
	f.protocolServers(t)
	f.updatePod(t, corev1.PodStatus{PodIP: "127.0.0.1", ContainerStatuses: []corev1.ContainerStatus{{Name: "task", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}})
	requested, err := f.svc.Cancel(t.Context(), "bench", f.e.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := storage.Open(t.Context(), f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	f.db = reopened
	t.Cleanup(func() { reopened.Close() })
	client, err := gatewayclient.NewHTTPClient(f.adminURL, f.adminToken, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.svc = service.New(reopened, f.files, execenv.New(reopened, nil, nil, "agent-admission", nil), nil)
	if err := f.svc.SetOrchestration(k8s.NewExecutionTestClient(f.kube), client, "ghcr.io/example/cp@sha256:"+strings.Repeat("d", 64)); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	if f.stops.Load() != 1 || f.record(t).Termination != nil || f.record(t).CancelRequestedAt != requested.CancelRequestedAt || f.registrations.Load() != 1 {
		t.Fatal("restart lost intent or re-signed")
	}
	p, err := f.kube.CoreV1().Pods(k8s.ExecutionNamespace).Get(t.Context(), "ap-"+f.e.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Spec.InitContainers[1].Image != f.e.CPImage {
		t.Fatal("CP upgrade mutated accepted image")
	}
	f.updatePod(t, terminalStatus("Error", 137, 9))
	f.reconcile(t)
	f.assertClean(t)
}

func TestExecutionLatePodAfterAbsenceCheckUsesExistingCleanupOwner(t *testing.T) {
	f := newExecFixture(t)
	f.reconcile(t)
	template, err := f.kube.CoreV1().Pods(k8s.ExecutionNamespace).Get(t.Context(), "ap-"+f.e.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	late := f.e
	late.ID = "exe-late"
	late.IdempotencyKey = "late"
	if _, _, err := f.db.AcceptExecution(t.Context(), late, execution.ExecutionAdmission{MaxActive: 4, CapacityBytes: service.StorageCapacityBytes}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.BeginExecutionCreation(t.Context(), late.ID, strings.Repeat("a", 64), f.auth.Load().InstanceID()); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	before, err := f.db.GetExecution(t.Context(), "bench", late.ID)
	if err != nil || !before.ResourcesCleaned || before.PodUID != "" {
		t.Fatalf("initial absence not handled: %+v %v", before, err)
	}
	template.Name = "ap-" + late.ID
	template.UID = ""
	template.ResourceVersion = ""
	template.Labels["execution-id"] = late.ID
	for i := range template.Spec.Volumes {
		if template.Spec.Volumes[i].Secret != nil {
			template.Spec.Volumes[i].Secret.SecretName = template.Name
		}
	}
	for i := range template.Spec.Containers {
		for j := range template.Spec.Containers[i].Env {
			env := &template.Spec.Containers[i].Env[j]
			if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil {
				env.ValueFrom.SecretKeyRef.Name = template.Name
			}
		}
	}
	if _, err := f.kube.CoreV1().Pods(k8s.ExecutionNamespace).Create(t.Context(), template, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	after, err := f.db.GetExecution(t.Context(), "bench", late.ID)
	if err != nil || !after.ResourcesCleaned || after.PodUID == "" || after.Termination.Reason != "pod_lost" {
		t.Fatalf("late cleanup lost fact: %+v %v", after, err)
	}
	if _, err := f.kube.CoreV1().Pods(k8s.ExecutionNamespace).Get(t.Context(), template.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatal("late Pod not reclaimed")
	}
	if f.registrations.Load() != 1 {
		t.Fatal("late Pod was reauthorized")
	}
}

func TestExecutionResourceCreateFailure(t *testing.T) {
	for _, resource := range []string{"secrets", "pods"} {
		t.Run(resource, func(t *testing.T) {
			f := newExecFixture(t)
			f.kube.PrependReactor("create", resource, func(a kt.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewForbidden(a.GetResource().GroupResource(), "resource", errors.New("admission denied"))
			})
			f.reconcile(t)
			e := f.record(t)
			if e.Termination == nil || e.Termination.Reason != "create_failed" || e.Artifact.Reason != "create_failed" {
				t.Fatalf("creation failure classification: %+v", e)
			}
			f.assertClean(t)
			f.reconcile(t)
			if f.registrations.Load() != 1 {
				t.Fatal("creation failure reauthorized")
			}
		})
	}
}

func TestExecutionOrphanSecretIsDiscovered(t *testing.T) {
	f := newExecFixture(t)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "ap-exe-orphan", Namespace: k8s.ExecutionNamespace, Labels: map[string]string{"app.kubernetes.io/name": "ap-execution", "app.kubernetes.io/part-of": "agent-platform", "execution-id": "exe-orphan"}}}
	created, err := f.kube.CoreV1().Secrets(k8s.ExecutionNamespace).Create(t.Context(), secret, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.kube.PrependReactor("delete", "secrets", func(a kt.Action) (bool, runtime.Object, error) {
		if a.(kt.DeleteAction).GetName() == created.Name {
			p := a.(kt.DeleteAction).GetDeleteOptions().Preconditions
			if p == nil || p.UID == nil || *p.UID != created.UID {
				t.Error("orphan deletion lacks discovered UID")
			}
		}
		return false, nil, nil
	})
	f.reconcile(t)
	if _, err := f.kube.CoreV1().Secrets(k8s.ExecutionNamespace).Get(t.Context(), created.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("orphan survives: %v", err)
	}
	if f.revocations.Load() == 0 {
		t.Fatal("orphan authorization not revoked")
	}
	if _, err := f.kube.CoreV1().Secrets(k8s.ExecutionNamespace).Get(t.Context(), "ap-"+f.e.ID, metav1.GetOptions{}); err != nil {
		t.Fatal("active Secret deleted")
	}
}

func TestExecutionSecretDiscoveryDoesNotDeleteReplacement(t *testing.T) {
	f := newExecFixture(t)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "ap-exe-orphan", Namespace: k8s.ExecutionNamespace, Labels: map[string]string{"app.kubernetes.io/name": "ap-execution", "app.kubernetes.io/part-of": "agent-platform", "execution-id": "exe-orphan"}}}
	if _, err := f.kube.CoreV1().Secrets(k8s.ExecutionNamespace).Create(t.Context(), secret, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.kube.PrependReactor("list", "secrets", func(a kt.Action) (bool, runtime.Object, error) {
		obj, err := f.kube.Tracker().Get(corev1.SchemeGroupVersion.WithResource("secrets"), k8s.ExecutionNamespace, secret.Name)
		if err != nil {
			t.Fatal(err)
		}
		old := obj.(*corev1.Secret).DeepCopy()
		replacement := old.DeepCopy()
		replacement.UID = "replacement"
		if err := f.kube.Tracker().Update(corev1.SchemeGroupVersion.WithResource("secrets"), replacement, k8s.ExecutionNamespace); err != nil {
			t.Fatal(err)
		}
		return true, &corev1.SecretList{Items: []corev1.Secret{*old}}, nil
	})
	if err := f.svc.Reconcile(t.Context()); !errors.Is(err, environment.ErrConflict) {
		t.Fatalf("replacement not rejected: %v", err)
	}
	if _, err := f.kube.CoreV1().Secrets(k8s.ExecutionNamespace).Get(t.Context(), secret.Name, metav1.GetOptions{}); err != nil {
		t.Fatal("replacement deleted")
	}
}

func TestExecutionSecretCreateConflictPreservesObject(t *testing.T) {
	f := newExecFixture(t)
	f.kube.PrependReactor("create", "secrets", func(a kt.Action) (bool, runtime.Object, error) {
		secret := a.(kt.CreateAction).GetObject().(*corev1.Secret).DeepCopy()
		secret.UID = "unverified"
		secret.Data = nil
		if err := f.kube.Tracker().Create(a.GetResource(), secret, a.GetNamespace()); err != nil {
			t.Fatal(err)
		}
		return true, nil, apierrors.NewAlreadyExists(a.GetResource().GroupResource(), secret.Name)
	})
	if err := f.svc.Reconcile(t.Context()); !errors.Is(err, environment.ErrConflict) {
		t.Fatalf("Secret conflict swallowed: %v", err)
	}
	e := f.record(t)
	if e.Termination.Reason != "create_failed" || e.SecretUID != "" || e.ResourcesCleaned {
		t.Fatalf("conflicting Secret adopted: %+v", e)
	}
	if _, err := f.kube.CoreV1().Secrets(k8s.ExecutionNamespace).Get(t.Context(), "ap-"+e.ID, metav1.GetOptions{}); err != nil {
		t.Fatal("conflicting Secret deleted")
	}
}

func TestExecutionLateSecretUsesExistingCleanupOwner(t *testing.T) {
	f := newExecFixture(t)
	f.reconcile(t)
	secret, err := f.kube.CoreV1().Secrets(k8s.ExecutionNamespace).Get(t.Context(), "ap-"+f.e.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.kube.CoreV1().Pods(k8s.ExecutionNamespace).Delete(t.Context(), "ap-"+f.e.ID, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	f.assertClean(t)
	secret.ResourceVersion = ""
	if _, err := f.kube.CoreV1().Secrets(k8s.ExecutionNamespace).Create(t.Context(), secret, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	f.assertClean(t)
	if f.record(t).Termination.Reason != "pod_lost" || f.registrations.Load() != 1 {
		t.Fatal("late Secret changed termination or authorization")
	}
}

func TestExecutionLateSecretReplacementKeepsDBOwner(t *testing.T) {
	f := newExecFixture(t)
	f.reconcile(t)
	secret, err := f.kube.CoreV1().Secrets(k8s.ExecutionNamespace).Get(t.Context(), "ap-"+f.e.ID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.kube.CoreV1().Pods(k8s.ExecutionNamespace).Delete(t.Context(), "ap-"+f.e.ID, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	f.assertClean(t)
	before := f.record(t)
	secret.UID = "replacement"
	if err := f.kube.Tracker().Create(corev1.SchemeGroupVersion.WithResource("secrets"), secret, k8s.ExecutionNamespace); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Reconcile(t.Context()); !errors.Is(err, environment.ErrConflict) {
		t.Fatalf("DB owner conflict swallowed: %v", err)
	}
	after := f.record(t)
	if after.SecretUID != before.SecretUID || !after.ResourcesCleaned || after.Termination.Reason != before.Termination.Reason {
		t.Fatalf("DB cleanup owner changed: %+v", after)
	}
	if _, err := f.kube.CoreV1().Secrets(k8s.ExecutionNamespace).Get(t.Context(), secret.Name, metav1.GetOptions{}); err != nil {
		t.Fatal("replacement deleted")
	}
}
