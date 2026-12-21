package k8s

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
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
	"sync/atomic"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	storage "github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/workerops"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/native/codex"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	kubescheme "k8s.io/client-go/kubernetes/scheme"
	kubeapps "k8s.io/client-go/kubernetes/typed/apps/v1"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
)

type bridgeFixtureAppsClient struct {
	kubernetes.Interface
	apps kubeapps.AppsV1Interface
}

func (c bridgeFixtureAppsClient) AppsV1() kubeapps.AppsV1Interface { return c.apps }

func TestBridgeWorkerReleaseWakeAndTargetIsolation(t *testing.T) {
	const workerA = "ctr-00000000000a"
	const workerB = "ctr-00000000000b"
	const workerBDial = workerB + ".agents.svc.cluster.local:4601"
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	operator, cs := newFakeOperator(t)
	// The fake tracker watches the namespace without applying field selectors.
	cs.PrependWatchReactor("secrets", func(action k8stesting.Action) (bool, watch.Interface, error) {
		request := action.(k8stesting.WatchActionImpl)
		upstream, err := cs.Tracker().Watch(request.GetResource(), request.GetNamespace(), request.ListOptions)
		if err != nil {
			return true, nil, err
		}
		selector := request.GetWatchRestrictions().Fields
		return true, watch.Filter(upstream, func(event watch.Event) (watch.Event, bool) {
			secret, ok := event.Object.(*corev1.Secret)
			return event, !ok || selector.Matches(fields.Set{"metadata.name": secret.Name})
		}), nil
	})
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
	env := environment.NewService(store, operator, operator, registrar, "agents", logger)
	app := agentconfig.NewApplication(store, nil, env, nil, nil)
	usecase.NewCreator(usecase.CreatorDeps{
		Store:       store,
		Environment: env,
		AgentConfig: app,
	})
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
		var ompInput *agentconfig.AppliedOMPInput
		if id == workerA {
			spec = bothAgentSpec()
			spec.CustomEnabled = true
			models := []byte("providers: {}\n")
			spec.OMP.ConfigSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(spec.OMP.ConfigYAML)))
			spec.OMP.ModelsSHA256 = fmt.Sprintf("%x", sha256.Sum256(models))
			profile := &agentconfig.OMPConfig{ID: "fixture-omp", Name: "fixture-omp", ConfigYAML: spec.OMP.ConfigYAML, ModelsYAML: string(models)}
			if err := store.CreateOMPConfig(ownerCtx, profile); err != nil {
				t.Fatal(err)
			}
			ompInput = &agentconfig.AppliedOMPInput{ConfigID: profile.ID, Version: 1, ConfigYAML: profile.ConfigYAML, ModelsYAML: profile.ModelsYAML,
				ConfigSHA256: spec.OMP.ConfigSHA256, ModelsSHA256: spec.OMP.ModelsSHA256}
			modelsStore := bridgeMust(NewOMPSecrets(operator))
			bridgeMust(modelsStore.EnsureInstanceModels(ctx, id, models))
		}
		spec.ContainerID, spec.Name = id, id
		spec.SecretRefs[0].SecretName = id + "-paseo-password"
		bridge := bridgeMust(workerBridge(id, environment.ResidentCombination{}))
		spec.Bridge = &bridge
		spec.StorageLayoutVersion = environment.StorageLayoutV2
		agents := []string{"codex"}
		if spec.CustomEnabled {
			agents = append(agents, "omp")
		}
		if id == workerB {
			spec.WorkerTerminalVersion = "1"
			spec.WorkerSkillsVersion = "1"
		}
		combination := environment.ResidentCombination{Base: environment.ResidentImage(spec.Image), Agents: make(map[string]environment.ResidentImage, len(agents))}
		for _, agent := range agents {
			combination.Agents[agent] = environment.ResidentImage(spec.AgentImages[agent])
		}
		combination.WorkerTerminalVersion = spec.WorkerTerminalVersion
		combination.WorkerSkillsVersion = spec.WorkerSkillsVersion
		if err := store.SetResidentCandidate(ctx, combination); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.CreateContainerIdempotent(ownerCtx, &usecase.CreateEnvironmentInput{Container: environment.Container{
			ID: id, Name: id, Framework: "codex", CatalogSnapshotJSON: string(catalog), ConfigJSON: `{}`,
			ResourcesJSON: `{"requests":{"cpu":"250m","memory":"512Mi"},"limits":{"cpu":"2","memory":"4Gi"}}`,
			CustomEnabled: spec.CustomEnabled,
		}, ResidentAgents: agents, CentralEnabled: true, OMPConfig: ompInput}, id, id, 0); err != nil {
			t.Fatal(err)
		}
		refs := bridgeMust(operator.Provision(ctx, spec))
		password := bridgeMust(secrets.Get(ctx, passwordSecretName(id), metav1.GetOptions{}))
		password.UID = types.UID(id + "-password")
		bridgeMust(secrets.Update(ctx, password, metav1.UpdateOptions{}))
		fixtureRefs[id] = refs
		if err := store.SetK8sRefs(ctx, id, environment.K8sRefs{Complete: true, Combination: &combination, Deployment: refs.Deployment,
			Service: refs.Service, IdentitySecret: refs.IdentitySecret, ConfigMap: refs.ConfigMap, VolumeClaims: refs.VolumeClaims, StorageLayoutVersion: refs.StorageLayoutVersion}); err != nil {
			t.Fatal(err)
		}
		if err := store.SetContainerStatus(ctx, id, "running"); err != nil {
			t.Fatal(err)
		}
	}
	reconcile() // settle the accepted template before simulating its controller.
	for _, id := range []string{workerA, workerB} {
		dep := bridgeMust(deployments.Get(ctx, id, metav1.GetOptions{}))
		terminalLabel := dep.Spec.Template.Labels["agentplatform.io/worker-terminal"]
		if (id == workerB && terminalLabel != "v1") || (id == workerA && terminalLabel != "") {
			t.Fatalf("unexpected terminal NetworkPolicy selection for %s: %q", id, terminalLabel)
		}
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
		leaf := bridgeMust(x509.ParseCertificate(pair.Certificate[0]))
		uid := strings.TrimPrefix(leaf.URIs[0].String(), bridgeIdentity+"worker/")
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodHead || r.URL.Path != "/v1/skills" || r.URL.Query().Get("podUid") != uid {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("X-AP-Worker-Pod-UID", uid)
			w.Header().Set("X-AP-Worker-Skills-Version", "1")
			w.WriteHeader(http.StatusNoContent)
		}))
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
	admission := bridgeMust(usecase.NewPaseoAdmission(ctx, env, store, operator, "example.test", "agents"))
	passwordA := bridgeMust(operator.ReadPaseoPassword(ctx, workerA))
	passwordB := bridgeMust(operator.ReadPaseoPassword(ctx, workerB))
	hostA, hostB := workerA+".example.test", workerB+".example.test"
	leaseA, err := admission.Admit(ctx, hostA, passwordA, false)
	if err != nil {
		if failure, ok := err.(*usecase.PaseoAdmissionError); ok {
			t.Fatalf("admit Custom-enabled Worker: %s (%s: %s)", failure.Code, failure.Stage, failure.Reason)
		}
		t.Fatalf("admit Custom-enabled Worker: %+v", err)
	}
	leaseB := bridgeMust(admission.Admit(ctx, hostB, passwordB, false))
	requireRejected := func(err error, code string) {
		t.Helper()
		failure, ok := err.(*usecase.PaseoAdmissionError)
		if !ok || failure.Code != code {
			t.Fatalf("wanted admission rejection %s, got %v", code, err)
		}
	}
	requireUnpublished := func(err error) {
		t.Helper()
		failure, ok := err.(*usecase.PaseoAdmissionError)
		if !ok || failure.Code != usecase.PaseoTargetUnavailable || failure.Stage != "published_target" || failure.Reason != "withdrawn_or_changed" {
			t.Fatalf("expected published_target/withdrawn_or_changed, got %+v", err)
		}
	}
	if leaseA.WorkerID != workerA || leaseB.WorkerID != workerB || leaseA.ServerID == leaseB.ServerID ||
		leaseA.Target.PodUID != "pod-a" || leaseB.Target.PodUID != "pod-b-old" {
		t.Fatal("unregistered Workers did not receive distinct identity and execution bindings")
	}
	if !slices.Equal(leaseA.WorkerProviders, []string{"codex", "omp"}) || !slices.Equal(leaseB.WorkerProviders, []string{"codex"}) {
		t.Fatal("admission did not return only the providers installed on each Worker")
	}
	older := bridgeMust(admission.Admit(ctx, hostA, passwordA, true))
	supported := bridgeMust(admission.Admit(ctx, hostB, passwordB, true))
	if older.WorkerSkillsVersion != "" || leaseB.WorkerSkillsVersion != "" || supported.WorkerSkillsVersion != "1" {
		t.Fatalf("Skills capability should require a pinned combination, a client offer, and current Pod evidence: %q, %q, %q",
			older.WorkerSkillsVersion, leaseB.WorkerSkillsVersion, supported.WorkerSkillsVersion)
	}
	t.Run("lifecycle client pressure does not block new admissions or withdraw a healthy target", func(t *testing.T) {
		var configMapUpdates atomic.Int32
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, path, _ := strings.Cut(r.URL.Path, "/namespaces/agents/")
			resource, name, _ := strings.Cut(path, "/")
			var object runtime.Object
			var err error
			options := metav1.ListOptions{LabelSelector: r.URL.Query().Get("labelSelector")}
			switch resource {
			case "deployments":
				object, err = deployments.Get(r.Context(), name, metav1.GetOptions{})
			case "replicasets":
				object, err = cs.AppsV1().ReplicaSets("agents").List(r.Context(), options)
			case "pods":
				object, err = pods.List(r.Context(), options)
			case "services":
				object, err = cs.CoreV1().Services("agents").Get(r.Context(), name, metav1.GetOptions{})
			case "secrets":
				object, err = secrets.Get(r.Context(), name, metav1.GetOptions{})
			case "configmaps":
				if r.Method == http.MethodPut {
					body, readErr := io.ReadAll(r.Body)
					var cm corev1.ConfigMap
					if readErr != nil {
						err = readErr
					} else if _, _, decodeErr := kubescheme.Codecs.UniversalDeserializer().Decode(body, nil, &cm); decodeErr != nil {
						err = decodeErr
					} else {
						object, err = maps.Update(r.Context(), &cm, metav1.UpdateOptions{})
						if err == nil {
							configMapUpdates.Add(1)
						}
					}
				} else {
					object, err = maps.Get(r.Context(), name, metav1.GetOptions{})
				}
			default:
				err = fmt.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(object)
		}))
		defer api.Close()
		real := bridgeMust(NewClient(api.URL, ClientAuth{BearerToken: "fixture"}, "", "agents"))
		real.bridge, real.bridgeDial = operator.bridge, operator.bridgeDial
		// Consume the lifecycle Apps burst as a concurrent reconciler would.
		// One token becomes available in four seconds, inside the shared probe's
		// budget but outside the admission caller's and publisher's deadlines.
		congested := bridgeMust(kubeapps.NewForConfig(&rest.Config{Host: api.URL, QPS: 0.25, Burst: 1}))
		if !congested.RESTClient().GetRateLimiter().TryAccept() {
			t.Fatal("fixture could not consume the lifecycle Apps burst")
		}
		real.clientset = bridgeFixtureAppsClient{Interface: cs, apps: congested}
		service := environment.NewService(store, real, real, registrar, "agents", logger)
		if err := service.SetWorkerBridge(workerBridge); err != nil {
			t.Fatal(err)
		}
		fresh := bridgeMust(usecase.NewPaseoAdmission(ctx, service, store, real, "example.test", "agents"))
		for _, worker := range []struct {
			host, password string
			want           usecase.PaseoExecutionTarget
		}{{hostA, passwordA, leaseA.Target}, {hostB, passwordB, leaseB.Target}} {
			request, cancel := context.WithTimeout(ctx, 600*time.Millisecond)
			got, err := fresh.Admit(request, worker.host, worker.password, false)
			cancel()
			if failure, ok := err.(*usecase.PaseoAdmissionError); ok {
				t.Errorf("admit %s: %s/%s (%s)", worker.host, failure.Stage, failure.Reason, failure.Code)
			} else if err != nil || got.Target != worker.want {
				t.Errorf("admit %s: target=%+v, err=%v", worker.host, got.Target, err)
			}
		}
		bridge := bridgeMust(workerBridge(workerB, environment.ResidentCombination{}))
		spec := testSpec()
		spec.ContainerID, spec.Bridge = workerB, &bridge
		publication, cancel := context.WithTimeout(ctx, 600*time.Millisecond)
		err := real.SyncBridgeTarget(publication, spec, fixtureRefs[workerB], func() string { return "pod-b-old" })
		cancel()
		if err != nil {
			t.Errorf("sync healthy target under lifecycle client pressure: %v", err)
		}
		if got := getTargets()[workerB+".json"]; got != bridgeTargetJSON(targetForPod("pod-b-old", workerB+".agents.svc.cluster.local")) {
			t.Errorf("publisher withdrew the healthy target: %s", got)
		}
		if got, err := fresh.Admit(ctx, hostB, passwordB, false); err != nil || got.Target != leaseB.Target {
			t.Errorf("admission after publisher recheck: target=%+v, err=%+v", got.Target, err)
		}
		t.Run("history target verification uses bridgeReads under congested default client and concurrent contention", func(t *testing.T) {
			storedA := environment.K8sRefs{
				Complete:   true,
				Deployment: fixtureRefs[workerA].Deployment,
				Service:    fixtureRefs[workerA].Service,
			}
			storedB := environment.K8sRefs{
				Complete:   true,
				Deployment: fixtureRefs[workerB].Deployment,
				Service:    fixtureRefs[workerB].Service,
			}
			realHistory := bridgeMust(NewClient(api.URL, ClientAuth{BearerToken: "fixture"}, "", "agents"))
			realHistory.bridge, realHistory.bridgeDial = operator.bridge, operator.bridgeDial
			congestedAll := bridgeMust(kubernetes.NewForConfig(&rest.Config{Host: api.URL, QPS: 0.25, Burst: 1}))
			if !congestedAll.CoreV1().RESTClient().GetRateLimiter().TryAccept() {
				t.Fatal("fixture could not consume congested default client burst")
			}
			realHistory.clientset = congestedAll
			verifyCtx, verifyCancel := context.WithTimeout(ctx, 600*time.Millisecond)
			err := realHistory.VerifyPaseoHistoryTarget(verifyCtx, workerA, storedA, "pod-a")
			verifyCancel()
			if err != nil {
				t.Fatalf("VerifyPaseoHistoryTarget blocked on congested default client: %v", err)
			}
			badCtx, badCancel := context.WithTimeout(ctx, 600*time.Millisecond)
			err = realHistory.VerifyPaseoHistoryTarget(badCtx, workerA, storedA, "pod-stale")
			badCancel()
			if !errors.Is(err, environment.ErrBridgeTargetChanged) {
				t.Fatalf("stale UID VerifyPaseoHistoryTarget = %v, want ErrBridgeTargetChanged", err)
			}

			// Concurrent contention: history target checks, cold admission, and a real
			// ConfigMap publication Update share bridgeReads (10 QPS / 30 Burst).
			cm, err := maps.Get(ctx, bridgeTargetConfigMap, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("read bridge target configmap: %v", err)
			}
			cm = cm.DeepCopy()
			delete(cm.Data, workerB+".json")
			if _, err := maps.Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
				t.Fatalf("clear workerB publication entry: %v", err)
			}
			updatesBefore := configMapUpdates.Load()

			realContend := bridgeMust(NewClient(api.URL, ClientAuth{BearerToken: "fixture"}, "", "agents"))
			realContend.bridge, realContend.bridgeDial = operator.bridge, operator.bridgeDial
			contendSvc := environment.NewService(store, realContend, realContend, registrar, "agents", logger)
			if err := contendSvc.SetWorkerBridge(workerBridge); err != nil {
				t.Fatal(err)
			}
			contendAdmission := bridgeMust(usecase.NewPaseoAdmission(ctx, contendSvc, store, realContend, "example.test", "agents"))
			contendCtx, contendCancel := context.WithTimeout(ctx, 2*time.Second)
			defer contendCancel()
			var wg sync.WaitGroup
			errCh := make(chan error, 12)
			for i := 0; i < 3; i++ {
				wg.Go(func() {
					if err := realContend.VerifyPaseoHistoryTarget(contendCtx, workerA, storedA, "pod-a"); err != nil {
						errCh <- fmt.Errorf("history A: %w", err)
					}
					if err := realContend.VerifyPaseoHistoryTarget(contendCtx, workerA, storedA, "pod-a"); err != nil {
						errCh <- fmt.Errorf("history A repeat: %w", err)
					}
				})
			}
			wg.Go(func() {
				if got, err := contendAdmission.Admit(contendCtx, hostA, passwordA, false); err != nil || got.Target != leaseA.Target {
					errCh <- fmt.Errorf("admit A: target=%+v err=%w", got.Target, err)
				}
			})
			wg.Go(func() {
				if err := realContend.SyncBridgeTarget(contendCtx, spec, fixtureRefs[workerB], func() string { return "pod-b-old" }); err != nil {
					errCh <- fmt.Errorf("sync B: %w", err)
				}
			})
			wg.Wait()
			close(errCh)
			for e := range errCh {
				t.Error(e)
			}
			if configMapUpdates.Load() <= updatesBefore {
				t.Fatalf("expected SyncBridgeTarget to perform a ConfigMap Update under contention, got %d updates", configMapUpdates.Load()-updatesBefore)
			}
			wantWorkerB := bridgeTargetJSON(targetForPod("pod-b-old", workerB+".agents.svc.cluster.local"))
			if got := getTargets()[workerB+".json"]; got != wantWorkerB {
				t.Fatalf("published workerB target = %s, want %s", got, wantWorkerB)
			}
			if err := realContend.VerifyPaseoHistoryTarget(contendCtx, workerB, storedB, "pod-b-old"); err != nil {
				t.Fatalf("VerifyPaseoHistoryTarget B after republish: %v", err)
			}
		})
	})
	_, err = admission.Admit(ctx, hostB, passwordA, false)
	requireRejected(err, usecase.PaseoInvalidCredentials)

	var publishedReadError error
	cs.PrependReactor("get", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.GetAction).GetName() == bridgeTargetConfigMap && publishedReadError != nil {
			return true, nil, publishedReadError
		}
		return false, nil, nil
	})
	publishedReadError = apierrors.NewTooManyRequests("fixture throttled", 1)
	_, err = admission.Admit(ctx, hostB, passwordB, false)
	requireRejected(err, usecase.PaseoTemporary)
	publishedReadError = apierrors.NewServiceUnavailable("fixture unavailable")
	_, err = admission.Admit(ctx, hostB, passwordB, false)
	requireRejected(err, usecase.PaseoTemporary)
	publishedReadError = fmt.Errorf("fixture unclassified read failure")
	_, err = admission.Admit(ctx, hostB, passwordB, false)
	requireRejected(err, usecase.PaseoTargetUnavailable)
	publishedReadError = nil

	t.Run("concurrent admissions share only transport evidence", func(t *testing.T) {
		cs.ClearActions()
		dial := operator.bridgeDial
		entered, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		var probes atomic.Int32
		operator.bridgeDial = func(probeCtx context.Context, network, address string) (net.Conn, error) {
			if address != workerBDial {
				return dial(probeCtx, network, address)
			}
			if probes.Add(1) == 1 {
				close(entered)
			}
			select {
			case <-probeCtx.Done():
				return nil, probeCtx.Err()
			case <-release:
				return dial(probeCtx, network, address)
			}
		}
		var failFirstPublication atomic.Bool
		failFirstPublication.Store(true)
		cs.PrependReactor("get", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.(k8stesting.GetAction).GetName() == bridgeTargetConfigMap && failFirstPublication.Swap(false) {
				return true, nil, apierrors.NewServiceUnavailable("fixture publication read failed")
			}
			return false, nil, nil
		})
		type admissionReply struct {
			result usecase.PaseoAdmissionResult
			err    error
		}
		admit := func(requestCtx context.Context) <-chan admissionReply {
			reply := make(chan admissionReply, 1)
			go func() {
				result, err := admission.Admit(requestCtx, hostB, passwordB, false)
				reply <- admissionReply{result, err}
			}()
			return reply
		}
		leaderCtx, cancelLeader := context.WithCancel(ctx)
		defer cancelLeader()
		leader := admit(leaderCtx)
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("admission did not reach the bridge")
		}
		first, second := admit(ctx), admit(ctx)
		waitForBridgeFixture(t, ctx, func() bool {
			group := &operator.admissionBridge
			group.mu.Lock()
			defer group.mu.Unlock()
			for _, flight := range group.active {
				return flight.waiters == 3
			}
			return false
		})
		cancelLeader()
		requireRejected((<-leader).err, usecase.PaseoTargetUnavailable)
		unblock()
		successes := 0
		for _, reply := range []admissionReply{<-first, <-second} {
			if reply.err != nil {
				requireRejected(reply.err, usecase.PaseoTemporary)
			} else if reply.result.Target == leaseB.Target {
				successes++
			}
		}
		operator.bridgeDial = dial
		if successes != 1 || probes.Load() != 1 {
			t.Fatalf("got %d successful admissions and %d bridge probes, want one of each", successes, probes.Load())
		}
	})
	dial := operator.bridgeDial
	operator.bridgeDial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if err := operator.ClearBridgeTarget(ctx, workerB); err != nil {
			return nil, err
		}
		return dial(ctx, network, address)
	}
	_, err = admission.Admit(ctx, hostB, passwordB, false)
	operator.bridgeDial = dial
	requireUnpublished(err)
	assertTarget(workerB, "")
	reconcileUntilPublished("pod-a", "pod-b-old")
	readmittedB := bridgeMust(admission.Admit(ctx, hostB, passwordB, false))
	if readmittedB.Target != leaseB.Target || !slices.Equal(readmittedB.WorkerProviders, []string{"codex"}) {
		t.Fatal("admission did not preserve the verified target and installed providers")
	}

	old := bridgeMust(secrets.Get(ctx, bridgeSecretName(workerB), metav1.GetOptions{}))
	if err := env.Release(ctx, workerB); err != nil {
		t.Fatal(err)
	}
	if dep := bridgeMust(deployments.Get(ctx, workerB, metav1.GetOptions{})); *dep.Spec.Replicas != 0 {
		t.Fatal("release left compute running")
	}
	assertTarget(workerA, "pod-a")
	assertTarget(workerB, "")
	releasedB := bridgeMust(admission.WorkerStates(ctx))
	if state := releasedB.Workers[workerB]; state.State != "released" || state.Revision <= leaseB.Revision ||
		releasedB.Version.Epoch != leaseB.Version.Epoch || releasedB.Version.Sequence <= leaseB.Version.Sequence {
		t.Fatalf("release did not fence admission %v: %v", leaseB.Version, releasedB)
	}
	_, err = admission.Admit(ctx, hostB, passwordB, false)
	requireRejected(err, usecase.PaseoReleased)
	if absent := bridgeMust(admission.PurgedWorkers(ctx, []string{workerA, workerB})).WorkerIDs; len(absent) != 0 {
		t.Fatalf("released Worker counted as purged: %v", absent)
	}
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
	_, err = admission.Admit(ctx, hostB, passwordB, false)
	requireRejected(err, usecase.PaseoTargetChanged)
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
	_, staleErr := admission.Admit(ctx, hostB, passwordB, false)
	if failure, ok := staleErr.(*usecase.PaseoAdmissionError); !ok || failure.Stage != "tls_probe" {
		t.Fatalf("admission must reject the old endpoint with current WorkerOps UID: %v", staleErr)
	}
	observed := bridgeMust(env.ObserveResident(ctx, workerB, ipcB.PodUID, true))
	if !observed.RuntimeMatches || !observed.TemplateMatches || observed.State != "updating" || observed.Reason != "bridge_target_pending" {
		t.Fatalf("healthy Pod and IPC with failed bridge publication: %+v", observed)
	}
	mu.Lock()
	bridgeAddresses[workerBDial] = newAddress
	mu.Unlock()
	_, err = admission.Admit(ctx, hostB, passwordB, false)
	requireUnpublished(err)
	reconcileUntilPublished("pod-a", "pod-b-new")
	assertTarget(workerA, "pod-a")
	assertTarget(workerB, "pod-b-new")
	observed = bridgeMust(env.ObserveResident(ctx, workerB, ipcB.PodUID, true))
	if observed.State != "complete" || observed.Reason != "" {
		t.Fatalf("current Pod target published but update incomplete: %+v", observed)
	}
	wokenB := bridgeMust(admission.Admit(ctx, hostB, passwordB, false))
	if wokenB.ServerID != leaseB.ServerID || wokenB.Target.PodUID != "pod-b-new" ||
		!slices.Equal(wokenB.WorkerProviders, []string{"codex"}) {
		t.Fatal("Wake changed logical identity or selected the old Pod")
	}
	if wokenB.Version.Epoch != releasedB.Version.Epoch || wokenB.Version.Sequence <= releasedB.Version.Sequence ||
		wokenB.Revision <= releasedB.Workers[workerB].Revision {
		t.Fatalf("wake did not advance the released generation: admission=%+v release=%+v", wokenB, releasedB)
	}
	passwordSecret := bridgeMust(secrets.Get(ctx, passwordSecretName(workerB), metav1.GetOptions{}))
	passwordSecret.UID = types.UID(workerB + "-rotated")
	passwordSecret.Data["password"] = []byte(passwordA)
	bridgeMust(secrets.Update(ctx, passwordSecret, metav1.UpdateOptions{}))
	_, err = admission.Admit(ctx, hostB, passwordB, false)
	requireRejected(err, usecase.PaseoInvalidCredentials)
	readmitted, err := admission.Admit(ctx, hostA, passwordA, false)
	if err != nil {
		var failure *usecase.PaseoAdmissionError
		if errors.As(err, &failure) {
			t.Fatalf("readmit A after B password rotation: %+v, stage=%s reason=%s", failure, failure.Stage, failure.Reason)
		}
		t.Fatalf("readmit A after B password rotation: %v", err)
	}
	if readmitted.Target != leaseA.Target {
		t.Fatal("rotating B changed A's target")
	}
	if err := env.Release(ctx, workerB); err != nil {
		t.Fatal(err)
	}
	if err := env.Purge(ctx, workerB); err != nil {
		t.Fatal(err)
	}
	if _, retained := getTargets()[workerB+".json"]; retained {
		t.Fatal("purged Worker retained a target publication")
	}
	assertTarget(workerA, "pod-a")
	if absent := bridgeMust(admission.PurgedWorkers(ctx, []string{workerA, workerB})).WorkerIDs; !slices.Equal(absent, []string{workerB}) {
		t.Fatalf("permanent deletion changed the wrong Workers: %v", absent)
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
	// Replace the actual Custom Pod while WorkerOps and the published target
	// still identify the previous Pod. Neither can authorize the replacement.
	if err := pods.Delete(ctx, podA.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	ready(createPod(workerA, "pod-a-replacement"))
	_, err = admission.Admit(ctx, hostA, passwordA, false)
	requireRejected(err, usecase.PaseoTargetChanged)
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
	return makeBridgeCertificateWithTTL(t, name, root, 30*24*time.Hour)
}

func makeBridgeCertificateWithTTL(t *testing.T, name string, root *bridgeTestCertificate, ttl time.Duration) bridgeTestCertificate {
	t.Helper()
	key := bridgeMust(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	now := time.Now()
	cert := &x509.Certificate{Subject: pkix.Name{CommonName: name}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(ttl), BasicConstraintsValid: true}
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

func TestBridgeTrustIssueLeafTTL(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name      string
		caTTL     time.Duration
		wantDelta time.Duration
		clamped   bool
	}{
		{name: "default-90d", caTTL: 180 * 24 * time.Hour, wantDelta: 90 * 24 * time.Hour},
		{name: "clamped-to-ca", caTTL: 30 * 24 * time.Hour, clamped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ca := makeBridgeCertificateWithTTL(t, "worker-root-"+tc.name, nil, tc.caTTL)
			clientCA := makeBridgeCertificateWithTTL(t, "client-root-"+tc.name, nil, tc.caTTL)
			roots := x509.NewCertPool()
			roots.AddCert(ca.cert)
			trust := &bridgeTrust{issuer: ca.cert, signer: ca.key, workerRoots: roots, clientCAPEM: clientCA.certPEM}
			data, err := trust.issue("pod-ttl-1", "ctr-000000000001.agents.svc.cluster.local", now)
			if err != nil {
				t.Fatalf("issue leaf: %v", err)
			}
			leaf, err := trust.projectedLeaf(&corev1.Secret{Data: data}, "pod-ttl-1", "ctr-000000000001.agents.svc.cluster.local")
			if err != nil {
				t.Fatalf("projectedLeaf: %v", err)
			}
			wantNotAfter := now.Add(tc.wantDelta)
			if tc.clamped {
				wantNotAfter = ca.cert.NotAfter
			}
			if !leaf.NotAfter.Equal(wantNotAfter) {
				t.Fatalf("leaf NotAfter = %v, want %v", leaf.NotAfter, wantNotAfter)
			}
		})
	}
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
