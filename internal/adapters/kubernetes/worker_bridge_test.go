package k8s

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/accounts"
	storage "github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/adapters/workerops"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/codex"
	settings "github.com/lorelum/agent-platform/internal/settings"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"
)

func TestBridgeWorkerReleaseWakeAndTargetIsolation(t *testing.T) {
	const workerA = "ctr-00000000000a"
	const workerB = "ctr-00000000000b"
	const workerBDial = workerB + ".agents.svc.cluster.local:4601"
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	operator, cs := newFakeOperator(t)
	secrets := cs.CoreV1().Secrets("agents")
	maps := cs.CoreV1().ConfigMaps("agents")
	deployments := cs.AppsV1().Deployments("agents")
	pods := cs.CoreV1().Pods("agents")
	workerCA := makeBridgeCertificate(t, "worker-root", nil)
	centralCA := makeBridgeCertificate(t, "client-root", nil)
	probe := makeBridgeCertificate(t, "probe", &centralCA)
	for name, data := range map[string]map[string][]byte{
		"bridge-worker-ca": {corev1.TLSCertKey: workerCA.certPEM, corev1.TLSPrivateKeyKey: workerCA.keyPEM},
		"bridge-cp-probe":  {corev1.TLSCertKey: probe.certPEM, corev1.TLSPrivateKeyKey: probe.keyPEM, "ca.crt": centralCA.certPEM},
	} {
		bridgeMust(secrets.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name}, Data: data}, metav1.CreateOptions{}))
	}
	if err := operator.ConfigureWorkerBridge(ctx, WorkerBridgeTLSRefs{WorkerCASecret: "bridge-worker-ca", ProbeSecret: "bridge-cp-probe"}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	bridgeAddresses, runtimeUIDs := map[string]string{}, map[string]string{}
	operator.bridgeDial = func(ctx context.Context, network, address string) (net.Conn, error) {
		mu.Lock()
		local := bridgeAddresses[address]
		mu.Unlock()
		if local == "" {
			return nil, fmt.Errorf("fixture has no route for %s", address)
		}
		return (&net.Dialer{}).DialContext(ctx, network, local)
	}
	ipc := bridgeMust(net.Listen("tcp", "127.0.0.1:0"))
	defer ipc.Close()
	matchToken := func(token string) string {
		for _, id := range []string{workerA, workerB} {
			if got, err := operator.GetIPCToken(ctx, id); err == nil && got == token {
				mu.Lock()
				uid := runtimeUIDs[id]
				mu.Unlock()
				return uid
			}
		}
		return ""
	}
	go serveBridgeTestIPC(ipc, matchToken)
	tokens := bridgeMust(NewIPCTokenSource(operator))
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	manager := workerops.NewManager(logger, tokens)
	registrar := workerops.NewManagerRegistrar(manager, tokens, "agents", ipc.Addr().String(), logger)
	for _, id := range []string{workerA, workerB} {
		defer manager.Unregister(context.Background(), id)
	}
	dbPath := filepath.Join(t.TempDir(), "bridge.db")
	store := bridgeMust(storage.Open(ctx, dbPath))
	defer store.Close()
	owner := accounts.User{ID: "bridge-owner", Username: "bridge-owner", Enabled: true, Revision: 1}
	if err := store.CreateAccount(ctx, owner); err != nil {
		t.Fatal(err)
	}
	ownerCtx := accounts.WithAccess(ctx, accounts.Access{ActorID: owner.ID, OwnerID: owner.ID})
	env := environment.NewService(store, operator, operator, registrar, &settings.Config{K8sNamespace: "agents"}, logger)
	app := agentconfig.NewApplication(store, nil, env, nil, nil)
	controlplane.NewCreator(store, env, app, 0)
	workerBridge := func(id string, _ environment.ResidentCombination) (environment.BridgeWorker, error) {
		return environment.BridgeWorker{
			WorkerURL:           "wss://paseo-central.agents.svc:6767/ws",
			WorkerHost:          id + ".example.test",
			WorkerTLSServerName: "paseo-workerops.example.test",
		}, nil
	}
	if err := env.SetWorkerBridge(workerBridge); err != nil {
		t.Fatal(err)
	}
	r := environment.NewReconciler(env, logger)
	reconcile := func() {
		t.Helper()
		if err := r.ReconcileOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}
	catalog := bridgeMust(json.Marshal(codex.DefaultConfig()))
	var fixtureRefs = map[string]environment.ObjectRefs{}
	for _, id := range []string{workerA, workerB} {
		spec := testSpec()
		spec.ContainerID, spec.Name = id, id
		spec.SecretRefs[0].SecretName = id + "-paseo-password"
		bridge := bridgeMust(workerBridge(id, environment.ResidentCombination{}))
		spec.Bridge = &bridge
		combination := environment.ResidentCombination{Base: environment.ResidentImage(spec.Image), Agents: map[string]environment.ResidentImage{"codex": environment.ResidentImage(spec.AgentImages["codex"])}}
		if err := store.SetResidentCandidate(ctx, combination); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.CreateContainerIdempotent(ownerCtx, &controlplane.CreateEnvironmentInput{Container: environment.Container{
			ID: id, Name: id, Framework: "codex", CatalogSnapshotJSON: string(catalog), ConfigJSON: `{}`,
			ResourcesJSON: `{"requests":{"cpu":"250m","memory":"512Mi"},"limits":{"cpu":"2","memory":"4Gi"}}`,
		}, ResidentAgents: []string{"codex"}}, id, id, 0); err != nil {
			t.Fatal(err)
		}
		refs := bridgeMust(operator.Provision(ctx, spec))
		password := bridgeMust(secrets.Get(ctx, passwordSecretName(id), metav1.GetOptions{}))
		password.UID = types.UID(id + "-password")
		bridgeMust(secrets.Update(ctx, password, metav1.UpdateOptions{}))
		fixtureRefs[id] = refs
		if err := store.SetK8sRefs(ctx, id, environment.K8sRefs{Complete: true, Combination: &combination, Deployment: refs.Deployment,
			Service: refs.Service, IdentitySecret: refs.IdentitySecret, ConfigMap: refs.ConfigMap, VolumeClaims: refs.VolumeClaims}); err != nil {
			t.Fatal(err)
		}
		if err := store.SetContainerStatus(ctx, id, "running"); err != nil {
			t.Fatal(err)
		}
	}
	reconcile() // settle the accepted template before simulating its controller.
	for _, id := range []string{workerA, workerB} {
		dep := bridgeMust(deployments.Get(ctx, id, metav1.GetOptions{}))
		want := map[string]string{
			"PASEO_WORKER_URL":             "wss://paseo-central.agents.svc:6767/ws",
			"PASEO_WORKER_HOST":            id + ".example.test",
			"PASEO_WORKER_TLS_SERVER_NAME": "paseo-workerops.example.test",
		}
		for _, value := range dep.Spec.Template.Spec.Containers[0].Env {
			if expected, ok := want[value.Name]; ok && value.Value == expected {
				delete(want, value.Name)
			}
		}
		if len(want) != 0 {
			t.Fatalf("Worker %s missing WorkerOps endpoint settings: %v", id, want)
		}
	}
	createPod := func(id, uid string) *corev1.Pod {
		t.Helper()
		dep := bridgeMust(deployments.Get(ctx, id, metav1.GetOptions{}))
		dep.Generation++
		dep.UID = types.UID(id + "-deployment")
		dep.Status.ObservedGeneration = dep.Generation
		bridgeMust(deployments.Update(ctx, dep, metav1.UpdateOptions{}))
		rs := bridgeMust(cs.AppsV1().ReplicaSets("agents").Create(ctx, &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{Name: uid + "-rs", UID: types.UID(uid + "-rs"), Labels: dep.Spec.Template.Labels,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(dep, appsv1.SchemeGroupVersion.WithKind("Deployment"))}},
			Spec: appsv1.ReplicaSetSpec{Template: *dep.Spec.Template.DeepCopy()},
		}, metav1.CreateOptions{}))
		return bridgeMust(pods.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: uid, UID: types.UID(uid), Labels: rs.Spec.Template.Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}},
			Spec: *rs.Spec.Template.Spec.DeepCopy(),
		}, metav1.CreateOptions{}))
	}
	ready := func(pod *corev1.Pod) {
		t.Helper()
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		for _, init := range pod.Spec.InitContainers {
			pod.Status.InitContainerStatuses = append(pod.Status.InitContainerStatuses, corev1.ContainerStatus{Name: init.Name, ImageID: "fixture", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}})
		}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "codex", ImageID: "fixture", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
		bridgeMust(pods.UpdateStatus(ctx, pod, metav1.UpdateOptions{}))
	}
	newEndpoint := func(id string, secret *corev1.Secret) string {
		t.Helper()
		pair := bridgeMust(tls.X509KeyPair(secret.Data[bridgeCertKey], secret.Data[bridgePrivateKey]))
		clientRoots := x509.NewCertPool()
		if !clientRoots.AppendCertsFromPEM(secret.Data[bridgeClientCA]) {
			t.Fatal("missing client trust")
		}
		server := httptest.NewUnstartedServer(http.NotFoundHandler())
		server.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}, ClientCAs: clientRoots, ClientAuth: tls.RequireAndVerifyClientCert}
		server.StartTLS()
		t.Cleanup(server.Close)
		address := server.Listener.Addr().String()
		mu.Lock()
		bridgeAddresses[id+".agents.svc.cluster.local:4601"] = address
		mu.Unlock()
		return address
	}
	getTargets := func() map[string]string {
		return bridgeMust(maps.Get(ctx, bridgeTargetConfigMap, metav1.GetOptions{})).Data
	}
	assertTarget := func(id, uid string) {
		t.Helper()
		want := `{"target":null}`
		if uid != "" {
			dns := id + ".agents.svc.cluster.local"
			want = fmt.Sprintf(`{"target":{"url":"wss://%s:4601/v1/process","podUid":"%s","tlsServerName":"%s","workerCaFile":"/etc/paseo-central/bridge/worker-ca.pem","clientCertFile":"/etc/paseo-central/bridge/client.pem","clientKeyFile":"/etc/paseo-central/bridge/client.key"}}`, dns, uid, dns)
		}
		if got := getTargets()[id+".json"]; got != want {
			t.Fatalf("target %s: got %s, want %s", id, got, want)
		}
	}
	// Bridge probes and WorkerOps registration reconcile independently. Wait
	// for the desired published UID without loosening the unavailable assertions.
	reconcileUntilPublished := func(uidA, uidB string) {
		t.Helper()
		waitForBridgeFixture(t, ctx, func() bool {
			reconcile()
			targets := getTargets()
			return strings.Contains(targets[workerA+".json"], `"podUid":"`+uidA+`"`) &&
				strings.Contains(targets[workerB+".json"], `"podUid":"`+uidB+`"`)
		})
	}
	podA, podB := createPod(workerA, "pod-a"), createPod(workerB, "pod-b-old")
	reconcile()
	for id, pod := range map[string]*corev1.Pod{workerA: podA, workerB: podB} {
		sec := bridgeMust(secrets.Get(ctx, bridgeSecretName(id), metav1.GetOptions{}))
		if sec.Annotations[bridgePodUIDKey] != string(pod.UID) || len(sec.Data) != 3 || podIsReady(pod) {
			t.Fatalf("incorrect pre-Ready Secret for %s", id)
		}
		assertTarget(id, "")
		newEndpoint(id, sec)
		ready(pod)
		mu.Lock()
		runtimeUIDs[id] = string(pod.UID)
		mu.Unlock()
		if err := registrar.Register(ctx, id, fixtureRefs[id]); err != nil {
			t.Fatal(err)
		}
	}
	// A competing Host may change the shared ConfigMap after the read.
	var conflicted bool
	cs.PrependReactor("update", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.UpdateAction).GetObject().(*corev1.ConfigMap).Name == bridgeTargetConfigMap && !conflicted {
			conflicted = true
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, bridgeTargetConfigMap, fmt.Errorf("fixture conflict"))
		}
		return false, nil, nil
	})
	reconcileUntilPublished("pod-a", "pod-b-old")
	assertTarget(workerA, "pod-a")
	assertTarget(workerB, "pod-b-old")
	if !conflicted {
		t.Fatal("did not exercise ConfigMap version conflict")
	}
	leaseKey := make([]byte, 32)
	if _, err := rand.Read(leaseKey); err != nil {
		t.Fatal(err)
	}
	admission := bridgeMust(controlplane.NewPaseoAdmission(env, store, operator, "example.test", "agents", leaseKey))
	passwordA := bridgeMust(operator.ReadPaseoPassword(ctx, workerA))
	passwordB := bridgeMust(operator.ReadPaseoPassword(ctx, workerB))
	hostA, hostB := workerA+".example.test", workerB+".example.test"
	leaseA := bridgeMust(admission.Admit(ctx, hostA, passwordA))
	leaseB := bridgeMust(admission.Admit(ctx, hostB, passwordB))
	requireRejected := func(err error, code string) {
		t.Helper()
		failure, ok := err.(*controlplane.PaseoAdmissionError)
		if !ok || failure.Code != code {
			t.Fatalf("wanted admission rejection %s, got %v", code, err)
		}
	}
	if leaseA.WorkerID != workerA || leaseB.WorkerID != workerB || leaseA.ServerID == leaseB.ServerID ||
		leaseA.Target.PodUID != "pod-a" || leaseB.Target.PodUID != "pod-b-old" {
		t.Fatal("unregistered Workers did not receive distinct identity and execution bindings")
	}
	if !slices.Equal(leaseA.WorkerProviders, []string{"codex"}) || !slices.Equal(leaseB.WorkerProviders, []string{"codex"}) {
		t.Fatal("admission did not return only the providers installed on each Worker")
	}
	_, err := admission.Admit(ctx, hostB, passwordA)
	requireRejected(err, controlplane.PaseoInvalidCredentials)

	var publishedReadError error
	cs.PrependReactor("get", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.GetAction).GetName() == bridgeTargetConfigMap && publishedReadError != nil {
			return true, nil, publishedReadError
		}
		return false, nil, nil
	})
	publishedReadError = apierrors.NewTooManyRequests("fixture throttled", 1)
	_, err = admission.Renew(ctx, leaseB.Grant)
	requireRejected(err, controlplane.PaseoTemporary)
	publishedReadError = apierrors.NewServiceUnavailable("fixture unavailable")
	_, err = admission.Renew(ctx, leaseB.Grant)
	requireRejected(err, controlplane.PaseoTemporary)
	publishedReadError = fmt.Errorf("fixture unclassified read failure")
	_, err = admission.Renew(ctx, leaseB.Grant)
	requireRejected(err, controlplane.PaseoTargetUnavailable)
	publishedReadError = nil

	dial := operator.bridgeDial
	operator.bridgeDial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if err := operator.ClearBridgeTarget(ctx, workerB); err != nil {
			return nil, err
		}
		return dial(ctx, network, address)
	}
	_, err = admission.Renew(ctx, leaseB.Grant)
	operator.bridgeDial = dial
	requireRejected(err, controlplane.PaseoTargetUnavailable)
	assertTarget(workerB, "")
	reconcileUntilPublished("pod-a", "pod-b-old")
	renewedB := bridgeMust(admission.Renew(ctx, leaseB.Grant))
	if renewedB.Target != leaseB.Target || !slices.Equal(renewedB.WorkerProviders, []string{"codex"}) {
		t.Fatal("renewal did not preserve the verified target and installed providers")
	}

	scheduleB := bridgeMust(admission.AuthorizeSchedule(ctx, leaseB.Grant, "schedule-b"))
	old := bridgeMust(secrets.Get(ctx, bridgeSecretName(workerB), metav1.GetOptions{}))
	if err := env.Release(ctx, workerB); err != nil {
		t.Fatal(err)
	}
	if dep := bridgeMust(deployments.Get(ctx, workerB, metav1.GetOptions{})); *dep.Spec.Replicas != 0 {
		t.Fatal("release left compute running")
	}
	assertTarget(workerA, "pod-a")
	assertTarget(workerB, "")
	_, err = admission.Admit(ctx, hostB, passwordB)
	requireRejected(err, controlplane.PaseoReleased)
	_, err = admission.Renew(ctx, leaseB.Grant)
	requireRejected(err, controlplane.PaseoReleased)
	_, err = admission.AdmitSchedule(ctx, scheduleB, "schedule-b")
	requireRejected(err, controlplane.PaseoReleased)
	leaseA = bridgeMust(admission.Renew(ctx, leaseA.Grant))
	if _, err := secrets.Get(ctx, old.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("release left old key: %v", err)
	}
	reconcile()
	assertTarget(workerB, "")
	if _, err := secrets.Get(ctx, old.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("released reconcile issued a leaf to the draining Pod: %v", err)
	}
	if err := pods.Delete(ctx, podB.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	bridgeMust(env.RequestWake(ctx, workerB))
	done := make(chan error, 1)
	go func() { done <- r.ReconcileOnce(ctx) }()
	waitForBridgeFixture(t, ctx, func() bool {
		dep, err := deployments.Get(ctx, workerB, metav1.GetOptions{})
		return err == nil && *dep.Spec.Replicas == 1
	})
	podB = createPod(workerB, "pod-b-new")
	var fresh *corev1.Secret
	waitForBridgeFixture(t, ctx, func() bool {
		var err error
		fresh, err = secrets.Get(ctx, old.Name, metav1.GetOptions{})
		return err == nil
	})
	if fresh.Annotations[bridgePodUIDKey] != string(podB.UID) || bytes.Equal(old.Data[bridgePrivateKey], fresh.Data[bridgePrivateKey]) {
		t.Fatal("replacement reused old Pod credential")
	}
	// An old authenticated WorkerOps UID cannot publish B even with new TLS.
	newAddress := newEndpoint(workerB, fresh)
	oldAddress := newEndpoint(workerB, old)
	mu.Lock()
	bridgeAddresses[workerBDial] = newAddress
	mu.Unlock()
	ready(podB)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	assertTarget(workerB, "")
	if err := manager.Unregister(ctx, workerB); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	runtimeUIDs[workerB] = "pod-b-new"
	bridgeAddresses[workerBDial] = oldAddress
	mu.Unlock()
	if err := registrar.Register(ctx, workerB, fixtureRefs[workerB]); err != nil {
		t.Fatal(err)
	}
	reconcile() // old Service endpoint (or lagging projection) presents the previous UID.
	assertTarget(workerB, "")
	ipcB, ok := manager.Snapshot(workerB)
	if !ok || ipcB.State != workerops.StateHealthy || ipcB.PodUID != string(podB.UID) {
		t.Fatalf("current WorkerOps must be healthy during the TLS failure: %+v", ipcB)
	}
	observed := bridgeMust(env.ObserveResident(ctx, workerB, ipcB.PodUID, true))
	if !observed.RuntimeMatches || !observed.TemplateMatches || observed.State != "updating" || observed.Reason != "bridge_target_pending" {
		t.Fatalf("healthy Pod and IPC with failed bridge publication: %+v", observed)
	}
	mu.Lock()
	bridgeAddresses[workerBDial] = newAddress
	mu.Unlock()
	reconcileUntilPublished("pod-a", "pod-b-new")
	assertTarget(workerA, "pod-a")
	assertTarget(workerB, "pod-b-new")
	observed = bridgeMust(env.ObserveResident(ctx, workerB, ipcB.PodUID, true))
	if observed.State != "complete" || observed.Reason != "" {
		t.Fatalf("current Pod target published but update incomplete: %+v", observed)
	}
	publishedReadError = apierrors.NewTooManyRequests("fixture throttled", 1)
	_, err = admission.Renew(ctx, leaseB.Grant)
	publishedReadError = nil
	requireRejected(err, controlplane.PaseoTargetChanged)
	wokenB := bridgeMust(admission.Admit(ctx, hostB, passwordB))
	scheduledB := bridgeMust(admission.AdmitSchedule(ctx, scheduleB, "schedule-b"))
	if wokenB.ServerID != leaseB.ServerID || wokenB.Target.PodUID != "pod-b-new" || scheduledB.Target != wokenB.Target ||
		!slices.Equal(scheduledB.WorkerProviders, []string{"codex"}) || !slices.Equal(scheduledB.Permissions, []string{"automation.execute"}) {
		t.Fatal("Wake or offline schedule changed logical identity or selected the old Pod")
	}
	passwordSecret := bridgeMust(secrets.Get(ctx, passwordSecretName(workerB), metav1.GetOptions{}))
	passwordSecret.UID = types.UID(workerB + "-rotated")
	passwordSecret.Data["password"] = []byte(passwordA)
	bridgeMust(secrets.Update(ctx, passwordSecret, metav1.UpdateOptions{}))
	_, err = admission.Admit(ctx, hostB, passwordB)
	requireRejected(err, controlplane.PaseoInvalidCredentials)
	_, err = admission.Renew(ctx, wokenB.Grant)
	requireRejected(err, controlplane.PaseoRevoked)
	_, err = admission.AdmitSchedule(ctx, scheduleB, "schedule-b")
	requireRejected(err, controlplane.PaseoRevoked)
	if renewed := bridgeMust(admission.Renew(ctx, leaseA.Grant)); renewed.Target != leaseA.Target {
		t.Fatal("rotating B changed A's target")
	}
	db := bridgeMust(sql.Open("sqlite", dbPath))
	defer db.Close()
	var auditText string
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(group_concat(detail_json), '') FROM audit_logs`).Scan(&auditText); err != nil {
		t.Fatal(err)
	}
	allMaps := bridgeMust(maps.List(ctx, metav1.ListOptions{}))
	cmText := string(bridgeMust(json.Marshal(allMaps)))
	if auditText == "" || strings.Contains(auditText+cmText, "BEGIN PRIVATE KEY") || strings.Contains(auditText+cmText, "BEGIN CERTIFICATE") {
		t.Fatal("missing lifecycle audit or credentials entered audit/ConfigMap")
	}
}

func bridgeMust[T any](val T, err error) T {
	if err != nil {
		panic(err)
	}
	return val
}

func waitForBridgeFixture(t *testing.T, ctx context.Context, check func() bool) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for !check() {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
}

type bridgeTestCertificate struct {
	certPEM, keyPEM []byte
	cert            *x509.Certificate
	key             *ecdsa.PrivateKey
}

func makeBridgeCertificate(t *testing.T, name string, root *bridgeTestCertificate) bridgeTestCertificate {
	t.Helper()
	key := bridgeMust(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	now := time.Now()
	cert := &x509.Certificate{Subject: pkix.Name{CommonName: name}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(30 * 24 * time.Hour), BasicConstraintsValid: true}
	issuer, signer := cert, key
	if root == nil {
		cert.IsCA, cert.KeyUsage = true, x509.KeyUsageCertSign
	} else {
		issuer, signer = root.cert, root.key
		cert.KeyUsage = x509.KeyUsageDigitalSignature
		cert.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		cert.URIs = []*url.URL{bridgeMust(url.Parse(bridgeIdentity + "central"))}
	}
	der := bridgeMust(x509.CreateCertificate(rand.Reader, cert, issuer, &key.PublicKey, signer))
	keyDER := bridgeMust(x509.MarshalPKCS8PrivateKey(key))
	return bridgeTestCertificate{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), bridgeMust(x509.ParseCertificate(der)), key}
}

func serveBridgeTestIPC(l net.Listener, matchToken func(string) string) {
	for {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			dec, enc := json.NewDecoder(conn), json.NewEncoder(conn)
			for {
				var req struct {
					ID     int    `json:"id"`
					Method string `json:"method"`
					Params struct {
						Token string `json:"token"`
					} `json:"params"`
				}
				if dec.Decode(&req) != nil {
					return
				}
				var result any
				switch req.Method {
				case "hello":
					uid := matchToken(req.Params.Token)
					result = workerops.HelloResult{OK: uid != "", ProtocolVersion: workerops.ProtocolVersion, RuntimeInstanceID: "fixture-" + uid, RuntimeVersion: "fixture", PodUID: uid}
				case "ping":
					result = map[string]any{"pong": true}
				default:
					return
				}
				if enc.Encode(map[string]any{"id": req.ID, "result": result}) != nil {
					return
				}
			}
		}()
	}
}
