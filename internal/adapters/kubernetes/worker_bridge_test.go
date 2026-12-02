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
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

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
		for _, id := range []string{"ctr-a", "ctr-b", "ctr-standalone"} {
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
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	manager := workerops.NewManager(logger, tokens)
	registrar := workerops.NewManagerRegistrar(manager, tokens, "agents", ipc.Addr().String(), logger)
	for _, id := range []string{"ctr-a", "ctr-b", "ctr-standalone"} {
		defer manager.Unregister(context.Background(), id)
	}
	dbPath := filepath.Join(t.TempDir(), "bridge.db")
	store := bridgeMust(storage.Open(ctx, dbPath))
	defer store.Close()
	env := environment.NewService(store, operator, operator, registrar, &settings.Config{K8sNamespace: "agents"}, logger)
	app := agentconfig.NewApplication(store, nil, env, nil, nil)
	controlplane.NewCreator(store, env, app, 0)
	if err := env.SetWorkerBridge(func(id string, target environment.ResidentCombination) (environment.BridgeWorker, error) {
		// The startup inventory also contains ctr-standalone.
		if id == "ctr-a" || id == "ctr-b" || id == "ctr-standalone" {
			return environment.BridgeWorker{}, nil
		}
		return environment.BridgeWorker{}, fmt.Errorf("unbound Host %s", id)
	}); err != nil {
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
	for _, id := range []string{"ctr-a", "ctr-b", "ctr-standalone"} {
		spec := testSpec()
		spec.ContainerID, spec.Name = id, id
		spec.SecretRefs[0].SecretName = id + "-paseo-password"
		if id != "ctr-standalone" {
			spec.Image = environment.ImageSpec{Repository: "ghcr.io/lorelum/agent-platform/resident-bridge-candidate", Tag: "sha256:" + strings.Repeat("a", 64)}
			spec.Bridge = &environment.BridgeWorker{}
		}
		combination := environment.ResidentCombination{Base: environment.ResidentImage(spec.Image), Agents: map[string]environment.ResidentImage{"codex": environment.ResidentImage(spec.AgentImages["codex"])}}
		if err := store.SetResidentCandidate(ctx, combination); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.CreateContainerIdempotent(ctx, &controlplane.CreateEnvironmentInput{Container: environment.Container{
			ID: id, Name: id, Framework: "codex", CatalogSnapshotJSON: string(catalog), ConfigJSON: `{}`,
			ResourcesJSON: `{"requests":{"cpu":"250m","memory":"512Mi"},"limits":{"cpu":"2","memory":"4Gi"}}`,
		}, ResidentAgents: []string{"codex"}}, id, id, 0); err != nil {
			t.Fatal(err)
		}
		refs := bridgeMust(operator.Provision(ctx, spec))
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
	standalone := bridgeMust(deployments.Get(ctx, "ctr-standalone", metav1.GetOptions{})).Spec.Template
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
	podA, podB := createPod("ctr-a", "pod-a"), createPod("ctr-b", "pod-b-old")
	reconcile()
	for id, pod := range map[string]*corev1.Pod{"ctr-a": podA, "ctr-b": podB} {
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
	reconcile()
	assertTarget("ctr-a", "pod-a")
	assertTarget("ctr-b", "pod-b-old")
	if !conflicted {
		t.Fatal("did not exercise ConfigMap version conflict")
	}
	old := bridgeMust(secrets.Get(ctx, bridgeSecretName("ctr-b"), metav1.GetOptions{}))
	if err := env.Release(ctx, "ctr-b"); err != nil {
		t.Fatal(err)
	}
	if dep := bridgeMust(deployments.Get(ctx, "ctr-b", metav1.GetOptions{})); *dep.Spec.Replicas != 0 {
		t.Fatal("release left compute running")
	}
	assertTarget("ctr-a", "pod-a")
	assertTarget("ctr-b", "")
	if _, err := secrets.Get(ctx, old.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("release left old key: %v", err)
	}
	reconcile()
	assertTarget("ctr-b", "")
	if _, err := secrets.Get(ctx, old.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("released reconcile issued a leaf to the draining Pod: %v", err)
	}
	if err := pods.Delete(ctx, podB.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	bridgeMust(env.RequestWake(ctx, "ctr-b"))
	done := make(chan error, 1)
	go func() { done <- r.ReconcileOnce(ctx) }()
	waitForBridgeFixture(t, ctx, func() bool {
		dep, err := deployments.Get(ctx, "ctr-b", metav1.GetOptions{})
		return err == nil && *dep.Spec.Replicas == 1
	})
	podB = createPod("ctr-b", "pod-b-new")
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
	newAddress := newEndpoint("ctr-b", fresh)
	oldAddress := newEndpoint("ctr-b", old)
	mu.Lock()
	bridgeAddresses["ctr-b.agents.svc.cluster.local:4601"] = newAddress
	mu.Unlock()
	ready(podB)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	assertTarget("ctr-b", "")
	if err := manager.Unregister(ctx, "ctr-b"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	runtimeUIDs["ctr-b"] = "pod-b-new"
	bridgeAddresses["ctr-b.agents.svc.cluster.local:4601"] = oldAddress
	mu.Unlock()
	if err := registrar.Register(ctx, "ctr-b", fixtureRefs["ctr-b"]); err != nil {
		t.Fatal(err)
	}
	reconcile() // old Service endpoint (or lagging projection) presents the previous UID.
	assertTarget("ctr-b", "")
	ipcB, ok := manager.Snapshot("ctr-b")
	if !ok || ipcB.State != workerops.StateHealthy || ipcB.PodUID != string(podB.UID) {
		t.Fatalf("current WorkerOps must be healthy during the TLS failure: %+v", ipcB)
	}
	observed := bridgeMust(env.ObserveResident(ctx, "ctr-b", ipcB.PodUID, true))
	if !observed.RuntimeMatches || !observed.TemplateMatches || observed.State != "updating" || observed.Reason != "bridge_target_pending" {
		t.Fatalf("healthy Pod and IPC with failed bridge publication: %+v", observed)
	}
	mu.Lock()
	bridgeAddresses["ctr-b.agents.svc.cluster.local:4601"] = newAddress
	mu.Unlock()
	reconcile()
	assertTarget("ctr-a", "pod-a")
	assertTarget("ctr-b", "pod-b-new")
	observed = bridgeMust(env.ObserveResident(ctx, "ctr-b", ipcB.PodUID, true))
	if observed.State != "complete" || observed.Reason != "" {
		t.Fatalf("current Pod target published but update incomplete: %+v", observed)
	}
	unlock := env.Lock("ctr-b")
	uid, revision, err := env.VerifiedBridgeWorker(ctx, "ctr-b")
	unlock()
	if err != nil || uid != "pod-b-new" || revision != 0 {
		t.Fatalf("verified Worker: %s rev %d: %v", uid, revision, err)
	}
	if _, exists := getTargets()["ctr-standalone.json"]; exists || !reflect.DeepEqual(standalone, bridgeMust(deployments.Get(ctx, "ctr-standalone", metav1.GetOptions{})).Spec.Template) {
		t.Fatal("startup inventory changed standalone Worker")
	}
	if _, err := secrets.Get(ctx, bridgeSecretName("ctr-standalone"), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("standalone acquired bridge material: %v", err)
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
