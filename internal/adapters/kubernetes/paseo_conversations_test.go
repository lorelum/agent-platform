package k8s

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/adapters/runworker"
	storage "github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	settings "github.com/lorelum/agent-platform/internal/settings"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestPaseoAgentConversationTwoIdleTabsClientGoRequests(t *testing.T) {
	ctx := context.Background()
	const ns, id, uid = "agents", "ctr-000000000001", "pod-current"
	dns := id + "." + ns + ".svc.cluster.local"
	refs := environment.K8sRefs{Deployment: id, Service: id, Complete: true, Combination: &environment.ResidentCombination{
		Base:   environment.ResidentImage{Repository: "fixture/worker", Tag: "base"},
		Agents: map[string]environment.ResidentImage{"omp": {Repository: "fixture/omp", Tag: "omp"}},
	}}
	labels := bridgeWorkerLabels(environment.ObjectRefs{ContainerID: id, Deployment: id})
	ownerRef := func(kind string, uid types.UID) []metav1.OwnerReference {
		controller := true
		return []metav1.OwnerReference{{Kind: kind, UID: uid, Controller: &controller}}
	}
	spec := corev1.PodSpec{
		Containers:     []corev1.Container{{Name: "codex", Image: refs.Combination.Base.Reference()}},
		InitContainers: []corev1.Container{{Name: "omp-assets", Image: refs.Combination.Agents["omp"].Reference()}},
	}
	pods := &corev1.PodList{Items: []corev1.Pod{{
		ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: uid, Labels: labels, OwnerReferences: ownerRef("ReplicaSet", "rs-uid")}, Spec: spec,
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses:     []corev1.ContainerStatus{{Name: "codex", ImageID: "worker", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
			InitContainerStatuses: []corev1.ContainerStatus{{Name: "omp-assets", ImageID: "omp", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}}},
		},
	}}}
	root := makeBridgeCertificate(t, "worker-root", nil)
	roots := x509.NewCertPool()
	roots.AddCert(root.cert)
	trust := &bridgeTrust{issuer: root.cert, signer: root.key, workerRoots: roots}
	certData := bridgeMust(trust.issue(uid, dns, time.Now()))
	pair := bridgeMust(tls.X509KeyPair(certData[bridgeCertKey], certData[bridgePrivateKey]))
	var bridgeProbes atomic.Int64
	bridge := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		bridgeProbes.Add(1)
		w.Header().Set("X-AP-Agent-Conversations", "1")
		w.WriteHeader(http.StatusNoContent)
	}))
	bridge.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert}
	bridge.StartTLS()
	defer bridge.Close()
	var requests atomic.Int64
	var replaced, withdrawn atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		var object any
		switch path := r.URL.Path; {
		case strings.HasSuffix(path, "/pods"):
			object = pods
			if replaced.Load() {
				copy := pods.DeepCopy()
				copy.Items[0].UID = "replacement"
				object = copy
			}
		case strings.HasSuffix(path, "/replicasets"):
			object = &appsv1.ReplicaSetList{Items: []appsv1.ReplicaSet{{ObjectMeta: metav1.ObjectMeta{Name: "rs", UID: "rs-uid", Labels: labels, OwnerReferences: ownerRef("Deployment", "dep-uid")}}}}
		case strings.Contains(path, "/deployments/"):
			object = &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: id, UID: "dep-uid", Labels: labels}, Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: spec}}}
		case strings.Contains(path, "/services/"):
			object = &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: id, Labels: labels}, Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, Selector: map[string]string{LabelWorker: id}, Ports: []corev1.ServicePort{{Name: "bridge", Port: bridgePort, TargetPort: intstr.FromInt(bridgePort)}}}}
		case strings.HasSuffix(path, "/"+bridgeSecretName(id)):
			object = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: bridgeSecretName(id), Labels: labels, Annotations: map[string]string{bridgePodUIDKey: uid}}, Data: certData}
		case strings.HasSuffix(path, "/"+passwordSecretName(id)):
			immutable := true
			object = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: passwordSecretName(id), UID: "fixture-credential", Labels: labels}, Immutable: &immutable, Data: map[string][]byte{"password": []byte(base64.RawURLEncoding.EncodeToString(make([]byte, 32)))}}
		case strings.HasSuffix(path, "/"+bridgeTargetConfigMap):
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: bridgeTargetConfigMap, Labels: targetConfigLabels()}}
			if !withdrawn.Load() {
				cm.Data = map[string]string{id + ".json": bridgeTargetJSON(targetForPod(uid, dns))}
			}
			object = cm
		default:
			t.Errorf("unexpected Kubernetes request %s %s", r.Method, path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(object)
	}))
	defer api.Close()
	clientset := bridgeMust(kubernetes.NewForConfig(&rest.Config{Host: api.URL, QPS: -1}))
	operator := &Client{namespace: ns, clientset: clientset, bridge: trust, bridgeDial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, bridge.Listener.Addr().String())
	}}
	store := bridgeMust(storage.Open(ctx, filepath.Join(t.TempDir(), "conversations.db")))
	defer store.Close()
	owner := accounts.User{ID: "history-owner", Username: "history-owner", Enabled: true, Revision: 1}
	if err := store.CreateAccount(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterEnvironment(ctx, &environment.Container{ID: id, Name: id, Framework: "omp", Status: "running", OwnerUserID: owner.ID, K8sRefsJSON: string(bridgeMust(json.Marshal(refs)))}); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	env := environment.NewService(store, operator, operator, nil, &settings.Config{K8sNamespace: ns}, logger)
	admission := bridgeMust(controlplane.NewPaseoAdmission(ctx, env, store, operator, "example.test", ns))
	runs := agentrun.New(store, runworker.New(store, operator), logger)
	admission.SetAgentConversations(runs)
	bridgeMust(runs.Publish(ctx, owner.ID, "summary", agentrun.Definition{Model: "offline/demo", SystemInstructions: "summarize", Tools: []string{}}))
	workerScope := agentrun.Scope{Owner: owner.ID, WorkerID: id, PodUID: uid}
	const polls = 10
	var tabs [2]agentrun.Snapshot
	for i := range tabs {
		receipt := bridgeMust(runs.Submit(ctx, owner.ID, agentrun.Submission{WorkerID: id, DefinitionID: "summary", RequestKey: string(rune('a' + i)), Input: "work"}))
		jobs := bridgeMust(store.PendingAgentRuns(ctx))
		if err := store.RecordAgentRun(ctx, jobs[0], agentrun.Failed, "", "fixture_before_start"); err != nil {
			t.Fatal(err)
		}
		tabs[i] = bridgeMust(runs.Snapshot(ctx, workerScope, receipt.ConversationID))
	}
	for range polls * len(tabs) {
		if _, _, err := admission.AgentConversations(ctx, id, uid, false); err != nil {
			t.Fatal(err)
		}
	}
	baseline, baselineBridge := requests.Swap(0), bridgeProbes.Swap(0)
	check := func(want string) {
		t.Helper()
		_, _, err := admission.AgentConversations(ctx, id, uid, true)
		if want == "" && err == nil {
			return
		}
		var refusal *controlplane.PaseoAdmissionError
		if want == "" || !errors.As(err, &refusal) || refusal.Code != want {
			t.Fatalf("history authorization = %v, want %q", err, want)
		}
	}
	for _, tab := range tabs {
		check("")
		bridgeMust(runs.Snapshot(ctx, workerScope, tab.ConversationID))
	}
	snapshots := requests.Swap(0)
	for range polls {
		for _, tab := range tabs {
			check("")
			p, err := runs.Events(ctx, workerScope, tab.ConversationID, tab.Cursor, nil)
			if err != nil || len(p.Events) != 0 || p.Cursor != tab.Cursor {
				t.Fatalf("idle page %+v, %v", p, err)
			}
		}
	}
	optimized, optimizedBridge := requests.Load(), bridgeProbes.Load()
	t.Logf("two idle tabs, %d polls each: Kubernetes %d -> %d, Worker HEAD %d -> %d, two initial snapshots %d Kubernetes requests", polls, baseline, optimized, baselineBridge, optimizedBridge, snapshots)
	if optimized >= baseline || optimizedBridge != 0 || baselineBridge != int64(polls*len(tabs)) {
		t.Fatal("idle reads still probe the Worker or did not reduce Kubernetes requests")
	}
	withdrawn.Store(true)
	check(controlplane.PaseoTargetChanged)
	withdrawn.Store(false)
	replaced.Store(true)
	check(controlplane.PaseoTargetChanged)
	replaced.Store(false)
	owner.Enabled, owner.Revision = false, 2
	if err := store.UpdateAccount(ctx, owner, 1); err != nil {
		t.Fatal(err)
	}
	check(controlplane.PaseoRevoked)
}
