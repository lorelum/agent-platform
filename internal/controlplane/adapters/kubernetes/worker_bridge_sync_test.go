package k8s

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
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
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	kubeapps "k8s.io/client-go/kubernetes/typed/apps/v1"
	kubescheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
)

// bridgeCASAPIServer wraps a fake.Clientset behind a real HTTP server that
// enforces strict ConfigMap resourceVersion CAS (HTTP 409 Conflict) and rejects
// unexpected mutations loudly so tests cannot pass via silent no-ops.
type bridgeCASAPIServer struct {
	cs     *fake.Clientset
	server *httptest.Server

	mu              sync.Mutex
	cmVersion       int64
	cmWritePayloads []map[string]string
	cmConflicts     int
	cmUpdates       int
	cmCreates       int
	getCounts       map[string]int
	hook            func(r *http.Request, resource, name string, cmBody *corev1.ConfigMap) (int, runtime.Object)
}

func newBridgeCASAPIServer(t *testing.T, cs *fake.Clientset) *bridgeCASAPIServer {
	t.Helper()
	s := &bridgeCASAPIServer{
		cs:        cs,
		cmVersion: 1,
		getCounts: make(map[string]int),
	}
	s.server = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	t.Cleanup(s.server.Close)
	return s
}

func (s *bridgeCASAPIServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	_, path, _ := strings.Cut(r.URL.Path, "/namespaces/agents/")
	resource, name, _ := strings.Cut(path, "/")
	ctx := r.Context()
	opts := metav1.ListOptions{LabelSelector: r.URL.Query().Get("labelSelector")}

	var cmBody *corev1.ConfigMap
	var rawBody []byte
	if r.Method == http.MethodPost || r.Method == http.MethodPut {
		rawBody, _ = io.ReadAll(r.Body)
		if resource == "configmaps" && len(rawBody) > 0 {
			var decoded corev1.ConfigMap
			if _, _, err := kubescheme.Codecs.UniversalDeserializer().Decode(rawBody, nil, &decoded); err == nil {
				cmBody = &decoded
			}
		}
	}

	s.mu.Lock()
	if r.Method == http.MethodGet && name != "" {
		s.getCounts[resource]++
	}
	hook := s.hook
	s.mu.Unlock()

	if hook != nil {
		if status, obj := hook(r, resource, name, cmBody); status != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			if obj != nil {
				_ = json.NewEncoder(w).Encode(obj)
			}
			return
		}
	}

	var obj runtime.Object
	var err error
	switch resource {
	case "deployments":
		if r.Method != http.MethodGet {
			err = fmt.Errorf("unexpected deployment write %s %s", r.Method, name)
		} else if name == "" {
			obj, err = s.cs.AppsV1().Deployments("agents").List(ctx, opts)
		} else {
			obj, err = s.cs.AppsV1().Deployments("agents").Get(ctx, name, metav1.GetOptions{})
		}
	case "replicasets":
		if r.Method != http.MethodGet {
			err = fmt.Errorf("unexpected replicaset write %s %s", r.Method, name)
		} else {
			obj, err = s.cs.AppsV1().ReplicaSets("agents").List(ctx, opts)
		}
	case "pods":
		if r.Method != http.MethodGet {
			err = fmt.Errorf("unexpected pod write %s %s", r.Method, name)
		} else {
			obj, err = s.cs.CoreV1().Pods("agents").List(ctx, opts)
		}
	case "services":
		if r.Method != http.MethodGet {
			err = fmt.Errorf("unexpected service write %s %s", r.Method, name)
		} else if name == "" {
			obj, err = s.cs.CoreV1().Services("agents").List(ctx, opts)
		} else {
			obj, err = s.cs.CoreV1().Services("agents").Get(ctx, name, metav1.GetOptions{})
		}
	case "persistentvolumeclaims":
		if r.Method != http.MethodGet {
			err = fmt.Errorf("unexpected pvc write %s %s", r.Method, name)
		} else if name == "" {
			obj, err = s.cs.CoreV1().PersistentVolumeClaims("agents").List(ctx, opts)
		} else {
			obj, err = s.cs.CoreV1().PersistentVolumeClaims("agents").Get(ctx, name, metav1.GetOptions{})
		}
	case "secrets":
		switch r.Method {
		case http.MethodGet:
			if name == "" {
				obj, err = s.cs.CoreV1().Secrets("agents").List(ctx, opts)
			} else {
				obj, err = s.cs.CoreV1().Secrets("agents").Get(ctx, name, metav1.GetOptions{})
			}
		case http.MethodPost:
			var sec corev1.Secret
			if _, _, decErr := kubescheme.Codecs.UniversalDeserializer().Decode(rawBody, nil, &sec); decErr != nil {
				err = decErr
			} else {
				obj, err = s.cs.CoreV1().Secrets("agents").Create(ctx, &sec, metav1.CreateOptions{})
			}
		case http.MethodPut:
			var sec corev1.Secret
			if _, _, decErr := kubescheme.Codecs.UniversalDeserializer().Decode(rawBody, nil, &sec); decErr != nil {
				err = decErr
			} else {
				obj, err = s.cs.CoreV1().Secrets("agents").Update(ctx, &sec, metav1.UpdateOptions{})
			}
		default:
			err = fmt.Errorf("unexpected secret method %s %s", r.Method, name)
		}
	case "configmaps":
		switch r.Method {
		case http.MethodGet:
			if name == "" {
				obj, err = s.cs.CoreV1().ConfigMaps("agents").List(ctx, opts)
			} else {
				obj, err = s.cs.CoreV1().ConfigMaps("agents").Get(ctx, name, metav1.GetOptions{})
			}
		case http.MethodPost:
			s.mu.Lock()
			if cmBody == nil {
				err = fmt.Errorf("invalid configmap create body")
			} else {
				cm := cmBody.DeepCopy()
				if cm.Name == bridgeTargetConfigMap {
					s.cmVersion++
					cm.ResourceVersion = strconv.FormatInt(s.cmVersion, 10)
					s.cmCreates++
					s.recordCMWriteLocked(cm.Data)
				}
				obj, err = s.cs.CoreV1().ConfigMaps("agents").Create(ctx, cm, metav1.CreateOptions{})
				if apierrors.IsAlreadyExists(err) && cm.Name == bridgeTargetConfigMap {
					s.cmConflicts++
				}
			}
			s.mu.Unlock()
		case http.MethodPut:
			s.mu.Lock()
			if cmBody == nil {
				err = fmt.Errorf("invalid configmap update body")
			} else if cmBody.Name == bridgeTargetConfigMap {
				cur, getErr := s.cs.CoreV1().ConfigMaps("agents").Get(ctx, bridgeTargetConfigMap, metav1.GetOptions{})
				if getErr != nil {
					err = getErr
				} else if cur.ResourceVersion != "" && cmBody.ResourceVersion != cur.ResourceVersion {
					s.cmConflicts++
					err = apierrors.NewConflict(corev1.Resource("configmaps"), bridgeTargetConfigMap, fmt.Errorf("resourceVersion mismatch: got %q want %q", cmBody.ResourceVersion, cur.ResourceVersion))
				} else {
					next := cmBody.DeepCopy()
					s.cmVersion++
					next.ResourceVersion = strconv.FormatInt(s.cmVersion, 10)
					s.cmUpdates++
					s.recordCMWriteLocked(next.Data)
					obj, err = s.cs.CoreV1().ConfigMaps("agents").Update(ctx, next, metav1.UpdateOptions{})
				}
			} else {
				obj, err = s.cs.CoreV1().ConfigMaps("agents").Update(ctx, cmBody, metav1.UpdateOptions{})
			}
			s.mu.Unlock()
		default:
			err = fmt.Errorf("unexpected configmap method %s %s", r.Method, name)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}

	if err != nil {
		var statusErr *apierrors.StatusError
		if errors.As(err, &statusErr) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(int(statusErr.Status().Code))
			_ = json.NewEncoder(w).Encode(statusErr.Status())
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(err.Error()))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(obj)
}

func (s *bridgeCASAPIServer) recordCMWriteLocked(data map[string]string) {
	cp := make(map[string]string, len(data))
	for k, v := range data {
		cp[k] = v
	}
	s.cmWritePayloads = append(s.cmWritePayloads, cp)
}

func (s *bridgeCASAPIServer) resetStats() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cmWritePayloads = nil
	s.cmConflicts = 0
	s.cmUpdates = 0
	s.cmCreates = 0
	s.getCounts = make(map[string]int)
}

func (s *bridgeCASAPIServer) targetData(t *testing.T) map[string]string {
	t.Helper()
	cm, err := s.cs.CoreV1().ConfigMaps("agents").Get(context.Background(), bridgeTargetConfigMap, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return map[string]string{}
	}
	if err != nil {
		t.Fatalf("get target configmap: %v", err)
	}
	return cm.Data
}

type bridgeSyncCluster struct {
	t          *testing.T
	ctx        context.Context
	cs         *fake.Clientset
	api        *bridgeCASAPIServer
	client     *Client
	store      *storage.Store
	env        *environment.Service
	admission  *usecase.PaseoAdmission
	reconciler *environment.Reconciler
	registrar  *workerops.ManagerRegistrar
	owner      accounts.User
	ownerCtx   context.Context
	ompInput   *agentconfig.AppliedOMPInput
	ompModels  []byte

	mu         sync.Mutex
	dialMap    map[string]string
	runtimeUID map[string]string
	probeHits  map[string]int
	specs      map[string]environment.WorkerSpec
	refs       map[string]environment.ObjectRefs
	passwords  map[string]string
	dialHook   func(ctx context.Context, network, address string, next func(context.Context, string, string) (net.Conn, error)) (net.Conn, error)
}

func newBridgeSyncCluster(t *testing.T, workerCount int, publishInitial bool) *bridgeSyncCluster {
	return newBridgeSyncClusterWithOMP(t, workerCount, 0, publishInitial)
}

func newBridgeSyncClusterWithOMP(t *testing.T, workerCount, ompCount int, publishInitial bool) *bridgeSyncCluster {
	t.Helper()
	ctx := context.Background()
	cs := fake.NewSimpleClientset()
	api := newBridgeCASAPIServer(t, cs)

	workerCA := makeBridgeCertificate(t, "worker-root", nil)
	centralCA := makeBridgeCertificate(t, "client-root", nil)
	probe := makeBridgeCertificate(t, "probe", &centralCA)
	for name, data := range map[string]map[string][]byte{
		"bridge-worker-ca": {corev1.TLSCertKey: workerCA.certPEM, corev1.TLSPrivateKeyKey: workerCA.keyPEM},
		"bridge-cp-probe":  {corev1.TLSCertKey: probe.certPEM, corev1.TLSPrivateKeyKey: probe.keyPEM, "ca.crt": centralCA.certPEM},
	} {
		bridgeMust(cs.CoreV1().Secrets("agents").Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name}, Data: data}, metav1.CreateOptions{}))
	}

	client := bridgeMust(NewClient(api.server.URL, ClientAuth{BearerToken: "fixture"}, "", "agents"))
	if err := client.ConfigureWorkerBridge(ctx, WorkerBridgeTLSRefs{WorkerCASecret: "bridge-worker-ca", ProbeSecret: "bridge-cp-probe"}); err != nil {
		t.Fatal(err)
	}

	c := &bridgeSyncCluster{
		t:          t,
		ctx:        ctx,
		cs:         cs,
		api:        api,
		client:     client,
		dialMap:    make(map[string]string),
		runtimeUID: make(map[string]string),
		probeHits:  make(map[string]int),
		specs:      make(map[string]environment.WorkerSpec),
		refs:       make(map[string]environment.ObjectRefs),
		passwords:  make(map[string]string),
	}

	baseDial := func(dctx context.Context, network, address string) (net.Conn, error) {
		c.mu.Lock()
		local := c.dialMap[address]
		c.mu.Unlock()
		if local == "" {
			return nil, fmt.Errorf("fixture has no route for %s", address)
		}
		return (&net.Dialer{}).DialContext(dctx, network, local)
	}
	client.bridgeDial = func(dctx context.Context, network, address string) (net.Conn, error) {
		c.mu.Lock()
		hook := c.dialHook
		c.mu.Unlock()
		if hook != nil {
			return hook(dctx, network, address, baseDial)
		}
		return baseDial(dctx, network, address)
	}

	ipc := bridgeMust(net.Listen("tcp", "127.0.0.1:0"))
	t.Cleanup(func() { _ = ipc.Close() })
	go serveBridgeTestIPC(ipc, func(token string) string {
		c.mu.Lock()
		ids := make([]string, 0, len(c.runtimeUID))
		for id := range c.runtimeUID {
			ids = append(ids, id)
		}
		c.mu.Unlock()
		for _, id := range ids {
			if sec, err := cs.CoreV1().Secrets("agents").Get(ctx, environment.IPCSecretName(id), metav1.GetOptions{}); err == nil && string(sec.Data[IPCSecretKey]) == token {
				c.mu.Lock()
				uid := c.runtimeUID[id]
				c.mu.Unlock()
				return uid
			}
		}
		return ""
	})

	logger := slog.New(slog.DiscardHandler)
	tokens := bridgeMust(NewIPCTokenSource(client))
	manager := workerops.NewManager(logger, tokens)
	registrar := workerops.NewManagerRegistrar(manager, tokens, "agents", ipc.Addr().String(), logger)
	c.registrar = registrar

	store := bridgeMust(storage.Open(ctx, filepath.Join(t.TempDir(), "sync.db")))
	t.Cleanup(func() { _ = store.Close() })
	c.store = store
	owner := accounts.User{ID: "owner-1", Username: "owner-1", Enabled: true, Revision: 1}
	if err := store.CreateAccount(ctx, owner); err != nil {
		t.Fatal(err)
	}
	c.owner = owner
	c.ownerCtx = accounts.WithAccess(ctx, accounts.Access{ActorID: owner.ID, OwnerID: owner.ID})

	if ompCount > 0 {
		spec := bothAgentSpec()
		models := []byte("providers: {}\n")
		cfgSHA := fmt.Sprintf("%x", sha256.Sum256([]byte(spec.OMP.ConfigYAML)))
		modelsSHA := fmt.Sprintf("%x", sha256.Sum256(models))
		profile := &agentconfig.OMPConfig{ID: "fixture-omp", Name: "fixture-omp", ConfigYAML: spec.OMP.ConfigYAML, ModelsYAML: string(models)}
		if err := store.CreateOMPConfig(c.ownerCtx, profile); err != nil {
			t.Fatal(err)
		}
		c.ompModels = models
		c.ompInput = &agentconfig.AppliedOMPInput{
			ConfigID: profile.ID, Version: 1, ConfigYAML: profile.ConfigYAML, ModelsYAML: profile.ModelsYAML,
			ConfigSHA256: cfgSHA, ModelsSHA256: modelsSHA,
		}
	}

	env := environment.NewService(store, client, client, registrar, "agents", logger)
	app := agentconfig.NewApplication(store, nil, env, nil, nil)
	usecase.NewCreator(usecase.CreatorDeps{Store: store, Environment: env, AgentConfig: app})
	workerBridge := func(id string, _ environment.ResidentCombination) (environment.BridgeWorker, error) {
		return environment.BridgeWorker{
			WorkerURL:           "wss://paseo-central.example.internal:6767/ws",
			WorkerHost:          id + ".example.internal",
			WorkerTLSServerName: "paseo-workerops.example.internal",
		}, nil
	}
	if err := env.SetWorkerBridge(workerBridge); err != nil {
		t.Fatal(err)
	}
	c.env = env
	c.reconciler = environment.NewReconciler(env, logger)
	c.admission = bridgeMust(usecase.NewPaseoAdmission(ctx, env, store, client, "example.internal", "agents"))

	catalog := bridgeMust(json.Marshal(codex.DefaultConfig()))
	for i := 0; i < workerCount; i++ {
		id := fmt.Sprintf("ctr-%012x", i+1)
		c.addReadyWorker(id, fmt.Sprintf("pod-%02d", i+1), catalog, workerBridge, i < ompCount, publishInitial)
		t.Cleanup(func() { _ = manager.Unregister(context.Background(), id) })
	}
	return c
}

func (c *bridgeSyncCluster) addReadyWorker(id, uid string, catalog []byte, workerBridge environment.BridgeResolver, withOMP, publish bool) {
	c.t.Helper()
	spec := testSpec()
	agents := []string{"codex"}
	var ompInput *agentconfig.AppliedOMPInput
	direct := &Client{clientset: c.cs, namespace: "agents", bridge: c.client.bridge}
	if withOMP {
		spec = bothAgentSpec()
		spec.CustomEnabled = true
		spec.OMP.ConfigSHA256 = c.ompInput.ConfigSHA256
		spec.OMP.ModelsSHA256 = c.ompInput.ModelsSHA256
		agents = append(agents, "omp")
		ompInput = c.ompInput
		modelsStore := bridgeMust(NewOMPSecrets(direct))
		bridgeMust(modelsStore.EnsureInstanceModels(c.ctx, id, c.ompModels))
	}
	spec.ContainerID, spec.Name = id, id
	spec.SecretRefs[0].SecretName = id + "-paseo-password"
	bridge := bridgeMust(workerBridge(id, environment.ResidentCombination{}))
	spec.Bridge = &bridge
	spec.StorageLayoutVersion = environment.StorageLayoutV2
	combination := environment.ResidentCombination{
		Base:   environment.ResidentImage(spec.Image),
		Agents: make(map[string]environment.ResidentImage, len(agents)),
	}
	for _, a := range agents {
		combination.Agents[a] = environment.ResidentImage(spec.AgentImages[a])
	}
	if err := c.store.SetResidentCandidate(c.ctx, combination); err != nil {
		c.t.Fatal(err)
	}
	if _, _, err := c.store.CreateContainerIdempotent(c.ownerCtx, &usecase.CreateEnvironmentInput{
		Container: environment.Container{
			ID: id, Name: id, Framework: "codex", CatalogSnapshotJSON: string(catalog), ConfigJSON: `{}`,
			ResourcesJSON: `{"requests":{"cpu":"250m","memory":"512Mi"},"limits":{"cpu":"2","memory":"4Gi"}}`,
			CustomEnabled: withOMP,
		},
		ResidentAgents: agents,
		CentralEnabled: true,
		OMPConfig:      ompInput,
	}, id, id, 0); err != nil {
		c.t.Fatal(err)
	}
	refs := bridgeMust(direct.Provision(c.ctx, spec))
	pw := bridgeMust(c.cs.CoreV1().Secrets("agents").Get(c.ctx, passwordSecretName(id), metav1.GetOptions{}))
	pw.UID = types.UID(id + "-pw-uid")
	bridgeMust(c.cs.CoreV1().Secrets("agents").Update(c.ctx, pw, metav1.UpdateOptions{}))
	c.passwords[id] = string(pw.Data["password"])

	if err := c.store.SetK8sRefs(c.ctx, id, environment.K8sRefs{
		Complete: true, Combination: &combination, Deployment: refs.Deployment, Service: refs.Service,
		IdentitySecret: refs.IdentitySecret, ConfigMap: refs.ConfigMap, VolumeClaims: refs.VolumeClaims,
		StorageLayoutVersion: refs.StorageLayoutVersion,
	}); err != nil {
		c.t.Fatal(err)
	}
	if err := c.store.SetContainerStatus(c.ctx, id, environment.StatusRunning); err != nil {
		c.t.Fatal(err)
	}

	// Settle accepted desired spec (e.g. Custom projection on OMP Workers) before creating Pod.
	if withOMP {
		settled := bridgeMust(c.store.GetContainer(c.ctx, id))
		spec.ExistingRefs = &refs
		_ = settled
	}

	dep := bridgeMust(c.cs.AppsV1().Deployments("agents").Get(c.ctx, id, metav1.GetOptions{}))
	dep.Generation = 1
	dep.UID = types.UID(id + "-dep")
	dep.Status.ObservedGeneration = 1
	bridgeMust(c.cs.AppsV1().Deployments("agents").Update(c.ctx, dep, metav1.UpdateOptions{}))

	rs := bridgeMust(c.cs.AppsV1().ReplicaSets("agents").Create(c.ctx, &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: uid + "-rs", UID: types.UID(uid + "-rs"), Labels: dep.Spec.Template.Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(dep, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
		},
		Spec: appsv1.ReplicaSetSpec{Template: *dep.Spec.Template.DeepCopy()},
	}, metav1.CreateOptions{}))
	pod := bridgeMust(c.cs.CoreV1().Pods("agents").Create(c.ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: uid, UID: types.UID(uid), Labels: rs.Spec.Template.Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))},
		},
		Spec: *rs.Spec.Template.Spec.DeepCopy(),
	}, metav1.CreateOptions{}))
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	for _, initC := range pod.Spec.InitContainers {
		pod.Status.InitContainerStatuses = append(pod.Status.InitContainerStatuses, corev1.ContainerStatus{
			Name: initC.Name, ImageID: "fixture", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
		})
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "codex", ImageID: "fixture", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	bridgeMust(c.cs.CoreV1().Pods("agents").UpdateStatus(c.ctx, pod, metav1.UpdateOptions{}))

	dns := id + ".agents.svc.cluster.local"
	leafData := bridgeMust(c.client.bridge.issue(uid, dns, time.Now()))
	sec := bridgeMust(c.cs.CoreV1().Secrets("agents").Create(c.ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: bridgeSecretName(id), Labels: bridgeWorkerLabels(refs), Annotations: map[string]string{bridgePodUIDKey: uid}},
		Data:       leafData,
	}, metav1.CreateOptions{}))
	c.startEndpoint(id, sec)

	c.mu.Lock()
	c.runtimeUID[id] = uid
	c.specs[id] = spec
	c.refs[id] = refs
	c.mu.Unlock()

	if err := c.registrar.Register(c.ctx, id, refs); err != nil {
		c.t.Fatal(err)
	}
	if publish {
		targetJSON := bridgeTargetJSON(targetForPod(uid, dns))
		cm, err := c.cs.CoreV1().ConfigMaps("agents").Get(c.ctx, bridgeTargetConfigMap, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			c.api.mu.Lock()
			c.api.cmVersion++
			rv := strconv.FormatInt(c.api.cmVersion, 10)
			c.api.mu.Unlock()
			bridgeMust(c.cs.CoreV1().ConfigMaps("agents").Create(c.ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: bridgeTargetConfigMap, ResourceVersion: rv, Labels: targetConfigLabels()},
				Data:       map[string]string{id + ".json": targetJSON},
			}, metav1.CreateOptions{}))
		} else {
			cm = cm.DeepCopy()
			if cm.Data == nil {
				cm.Data = make(map[string]string)
			}
			cm.Data[id+".json"] = targetJSON
			c.api.mu.Lock()
			c.api.cmVersion++
			cm.ResourceVersion = strconv.FormatInt(c.api.cmVersion, 10)
			c.api.mu.Unlock()
			bridgeMust(c.cs.CoreV1().ConfigMaps("agents").Update(c.ctx, cm, metav1.UpdateOptions{}))
		}
	}
}

func (c *bridgeSyncCluster) startEndpoint(id string, sec *corev1.Secret) {
	c.t.Helper()
	pair := bridgeMust(tls.X509KeyPair(sec.Data[bridgeCertKey], sec.Data[bridgePrivateKey]))
	clientRoots := x509.NewCertPool()
	if !clientRoots.AppendCertsFromPEM(sec.Data[bridgeClientCA]) {
		c.t.Fatal("missing client CA")
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		c.mu.Lock()
		c.probeHits[id]++
		c.mu.Unlock()
		http.NotFound(w, nil)
	}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}, ClientCAs: clientRoots, ClientAuth: tls.RequireAndVerifyClientCert}
	srv.StartTLS()
	c.t.Cleanup(srv.Close)
	c.mu.Lock()
	c.dialMap[id+".agents.svc.cluster.local:4601"] = srv.Listener.Addr().String()
	c.mu.Unlock()
}

func (c *bridgeSyncCluster) uidFunc(id string) func() string {
	return func() string {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.runtimeUID[id]
	}
}

func statusObj(err *apierrors.StatusError) runtime.Object {
	st := err.Status()
	return &st
}

func TestBridgeSyncTransientErrorsCombinedPriorityAndDefinitiveWithdrawal(t *testing.T) {
	c := newBridgeSyncCluster(t, 2, true)
	workerA := "ctr-000000000001"
	workerB := "ctr-000000000002"
	wantA := bridgeTargetJSON(targetForPod("pod-01", workerA+".agents.svc.cluster.local"))
	wantB := bridgeTargetJSON(targetForPod("pod-02", workerB+".agents.svc.cluster.local"))

	t.Run("transient 429 503 and K8s 403 preserve published target without null writes", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			err    *apierrors.StatusError
		}{
			{"429", http.StatusTooManyRequests, apierrors.NewTooManyRequests("throttled", 1)},
			{"503", http.StatusServiceUnavailable, apierrors.NewServiceUnavailable("apiserver busy")},
			{"403", http.StatusForbidden, apierrors.NewForbidden(corev1.Resource("services"), workerA, errors.New("cp rbac denied"))},
		} {
			c.api.resetStats()
			c.api.mu.Lock()
			c.api.hook = func(r *http.Request, resource, name string, _ *corev1.ConfigMap) (int, runtime.Object) {
				if r.Method == http.MethodGet && resource == "services" && name == workerA {
					return tc.status, statusObj(tc.err)
				}
				return 0, nil
			}
			c.api.mu.Unlock()

			err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerA], c.refs[workerA], c.uidFunc(workerA))
			c.api.mu.Lock()
			c.api.hook = nil
			c.api.mu.Unlock()
			if err == nil {
				t.Fatalf("%s: expected SyncBridgeTarget error", tc.name)
			}
			if got := c.api.targetData(t)[workerA+".json"]; got != wantA {
				t.Fatalf("%s withdrew healthy target: got %s, want %s", tc.name, got, wantA)
			}
			c.api.mu.Lock()
			writes := len(c.api.cmWritePayloads)
			c.api.mu.Unlock()
			if writes != 0 {
				t.Fatalf("%s wrote ConfigMap %d times, want 0", tc.name, writes)
			}
			lease, err := c.admission.Admit(c.ctx, workerA+".example.internal", c.passwords[workerA], false)
			if err != nil || lease.Target.PodUID != "pod-01" {
				t.Fatalf("Admit after %s: target=%+v err=%v", tc.name, lease.Target, err)
			}
		}
	})

	t.Run("CP shared probe certificate expiry fails sync and admission without withdrawing healthy Workers", func(t *testing.T) {
		origSecret := bridgeMust(c.cs.CoreV1().Secrets("agents").Get(c.ctx, "bridge-cp-probe", metav1.GetOptions{})).DeepCopy()
		badSecret := origSecret.DeepCopy()
		badSecret.Data[corev1.TLSCertKey] = []byte("invalid-probe-cert")
		bridgeMust(c.cs.CoreV1().Secrets("agents").Update(c.ctx, badSecret, metav1.UpdateOptions{}))

		c.client.bridge.probeMu.Lock()
		origNow := c.client.bridge.now
		expiredAt := c.client.bridge.probe.Leaf.NotAfter.Add(time.Hour)
		c.client.bridge.now = func() time.Time { return expiredAt }
		c.client.bridge.probeNextRefresh = time.Time{}
		c.client.bridge.probeMu.Unlock()
		defer func() {
			bridgeMust(c.cs.CoreV1().Secrets("agents").Update(c.ctx, origSecret, metav1.UpdateOptions{}))
			c.client.bridge.probeMu.Lock()
			c.client.bridge.now = origNow
			c.client.bridge.probeLastErr = nil
			c.client.bridge.probeNextRefresh = time.Time{}
			c.client.bridge.probeMu.Unlock()
		}()

		c.api.resetStats()
		for _, id := range []string{workerA, workerB} {
			if err := c.client.SyncBridgeTarget(c.ctx, c.specs[id], c.refs[id], c.uidFunc(id)); err == nil {
				t.Fatalf("worker %s: expected SyncBridgeTarget error when CP probe cert is expired", id)
			}
			if _, err := c.admission.Admit(c.ctx, id+".example.internal", c.passwords[id], false); err == nil {
				t.Fatalf("worker %s: expected Admit to fail closed when CP probe cert is expired", id)
			}
		}
		c.api.mu.Lock()
		writes := len(c.api.cmWritePayloads)
		c.api.mu.Unlock()
		if writes != 0 {
			t.Fatalf("CP probe cert expiry wrote ConfigMap %d times, want 0", writes)
		}
		data := c.api.targetData(t)
		if data[workerA+".json"] != wantA || data[workerB+".json"] != wantB {
			t.Fatalf("CP probe cert expiry withdrew healthy Workers: A=%s B=%s", data[workerA+".json"], data[workerB+".json"])
		}
	})

	t.Run("main clientset rate-limiter deadline in ReconcileOnce with valid parent ctx preserves target", func(t *testing.T) {
		c.api.resetStats()
		// Drain an AppsV1 client at 0.01 QPS (100s/token > 30s opCtx deadline) so
		// operator.Reconcile hits a real client-go rate-limiter deadline error in <1ms
		// while parent ctx stays valid and CoreV1 ConfigMap writes remain allowed!
		congestedApps := bridgeMust(kubeapps.NewForConfig(&rest.Config{Host: c.api.server.URL, QPS: 0.01, Burst: 1}))
		if !congestedApps.RESTClient().GetRateLimiter().TryAccept() {
			t.Fatal("could not drain congested AppsV1 burst")
		}
		origClientset := c.client.clientset
		c.client.clientset = bridgeFixtureAppsClient{Interface: origClientset, apps: congestedApps}
		defer func() { c.client.clientset = origClientset }()

		if err := c.reconciler.ReconcileOnce(c.ctx); err == nil || !clientThrottleDeadline(err) {
			t.Fatalf("expected real client-go throttle deadline error from ReconcileOnce ListManaged, got %v", err)
		}
		c.api.mu.Lock()
		writes := len(c.api.cmWritePayloads)
		c.api.mu.Unlock()
		if writes != 0 {
			t.Fatalf("main clientset throttle timeout triggered %d ConfigMap writes, want 0", writes)
		}
		data := c.api.targetData(t)
		if data[workerA+".json"] != wantA || data[workerB+".json"] != wantB {
			t.Fatalf("main clientset throttle timeout withdrew healthy targets: A=%s B=%s", data[workerA+".json"], data[workerB+".json"])
		}
		// Restore main clientset and confirm independent cold admission succeeds.
		c.client.clientset = origClientset
		if lease, err := c.admission.Admit(c.ctx, workerA+".example.internal", c.passwords[workerA], false); err != nil || lease.Target.PodUID != "pod-01" {
			t.Fatalf("Admit after main clientset throttle recovery: target=%+v err=%v", lease.Target, err)
		}
	})

	t.Run("409 conflict exhaustion on real publish Update does not repeat mTLS probe or write null", func(t *testing.T) {
		cm := bridgeMust(c.cs.CoreV1().ConfigMaps("agents").Get(c.ctx, bridgeTargetConfigMap, metav1.GetOptions{})).DeepCopy()
		delete(cm.Data, workerB+".json")
		c.api.mu.Lock()
		c.api.cmVersion++
		cm.ResourceVersion = strconv.FormatInt(c.api.cmVersion, 10)
		c.api.mu.Unlock()
		bridgeMust(c.cs.CoreV1().ConfigMaps("agents").Update(c.ctx, cm, metav1.UpdateOptions{}))

		c.api.resetStats()
		c.mu.Lock()
		c.probeHits[workerB] = 0
		c.mu.Unlock()
		var publishConflicts, nullAttempts atomic.Int32
		c.api.mu.Lock()
		c.api.hook = func(r *http.Request, resource, name string, cmBody *corev1.ConfigMap) (int, runtime.Object) {
			if r.Method == http.MethodPut && resource == "configmaps" && name == bridgeTargetConfigMap && cmBody != nil {
				val := cmBody.Data[workerB+".json"]
				if val == `{"target":null}` {
					nullAttempts.Add(1)
					return 0, nil // Explicitly allow withdrawal writes to expose any bogus fallback.
				}
				if strings.Contains(val, `"podUid":"pod-02"`) {
					publishConflicts.Add(1)
					return http.StatusConflict, statusObj(apierrors.NewConflict(corev1.Resource("configmaps"), bridgeTargetConfigMap, errors.New("external writer")))
				}
			}
			return 0, nil
		}
		c.api.mu.Unlock()

		err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerB], c.refs[workerB], c.uidFunc(workerB))
		c.api.mu.Lock()
		c.api.hook = nil
		c.api.mu.Unlock()
		if !apierrors.IsConflict(err) {
			t.Fatalf("expected conflict exhaustion error, got %v", err)
		}
		if publishConflicts.Load() < 2 {
			t.Fatalf("expected bounded conflict retries on real publish Update, got %d attempts", publishConflicts.Load())
		}
		if nullAttempts.Load() != 0 {
			t.Fatalf("conflict exhaustion triggered %d bogus null withdrawal writes, want 0", nullAttempts.Load())
		}
		c.mu.Lock()
		probes := c.probeHits[workerB]
		c.mu.Unlock()
		if probes != 1 {
			t.Fatalf("409 conflict retries ran %d mTLS probes, want exactly 1 (probe must not repeat on 409)", probes)
		}
		data := c.api.targetData(t)
		if data[workerA+".json"] != wantA {
			t.Fatalf("workerA entry corrupted during workerB 409 exhaustion: %s", data[workerA+".json"])
		}
		if _, exists := data[workerB+".json"]; exists {
			t.Fatalf("workerB entry unexpectedly written: %s", data[workerB+".json"])
		}
		if err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerB], c.refs[workerB], c.uidFunc(workerB)); err != nil {
			t.Fatalf("republish workerB: %v", err)
		}
		if got := c.api.targetData(t)[workerB+".json"]; got != wantB {
			t.Fatalf("workerB target after recovery = %s, want %s", got, wantB)
		}
	})

	t.Run("ConfigMap Create AlreadyExists exhaustion does not write null", func(t *testing.T) {
		savedCM := bridgeMust(c.cs.CoreV1().ConfigMaps("agents").Get(c.ctx, bridgeTargetConfigMap, metav1.GetOptions{})).DeepCopy()
		if err := c.cs.CoreV1().ConfigMaps("agents").Delete(c.ctx, bridgeTargetConfigMap, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_, _ = c.cs.CoreV1().ConfigMaps("agents").Create(c.ctx, savedCM, metav1.CreateOptions{})
		}()

		c.api.resetStats()
		c.mu.Lock()
		c.probeHits[workerA] = 0
		c.mu.Unlock()
		var createConflicts, nullAttempts atomic.Int32
		c.api.mu.Lock()
		c.api.hook = func(r *http.Request, resource, _ string, cmBody *corev1.ConfigMap) (int, runtime.Object) {
			if r.Method == http.MethodPost && resource == "configmaps" && cmBody != nil && cmBody.Name == bridgeTargetConfigMap {
				if cmBody.Data[workerA+".json"] == `{"target":null}` {
					nullAttempts.Add(1)
					return 0, nil
				}
				createConflicts.Add(1)
				return http.StatusConflict, statusObj(apierrors.NewAlreadyExists(corev1.Resource("configmaps"), bridgeTargetConfigMap))
			}
			return 0, nil
		}
		c.api.mu.Unlock()

		err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerA], c.refs[workerA], c.uidFunc(workerA))
		c.api.mu.Lock()
		c.api.hook = nil
		c.api.mu.Unlock()
		if !apierrors.IsAlreadyExists(err) {
			t.Fatalf("expected AlreadyExists exhaustion error, got %v", err)
		}
		if createConflicts.Load() < 2 || nullAttempts.Load() != 0 {
			t.Fatalf("AlreadyExists exhaustion: createConflicts=%d nullAttempts=%d", createConflicts.Load(), nullAttempts.Load())
		}
		c.mu.Lock()
		probes := c.probeHits[workerA]
		c.mu.Unlock()
		if probes != 1 {
			t.Fatalf("AlreadyExists retries ran %d mTLS probes, want 1", probes)
		}
	})

	t.Run("cancellation during lock wait exits promptly without withdrawal", func(t *testing.T) {
		unlock, _, err := c.client.lockBridgePublication(c.ctx)
		if err != nil {
			t.Fatal(err)
		}
		// 2nd uid() call happens strictly after verifyBridgeTargetEvidence completes
		// and right before entering commitBridgeTargetKey -> lockBridgePublication.
		var uidCalls atomic.Int32
		enteredLockWait := make(chan struct{})
		uidHook := func() string {
			if uidCalls.Add(1) == 2 {
				close(enteredLockWait)
			}
			return c.uidFunc(workerA)()
		}
		c.api.resetStats()

		cancelCtx, cancel := context.WithCancel(c.ctx)
		done := make(chan error, 1)
		go func() {
			done <- c.client.SyncBridgeTarget(cancelCtx, c.specs[workerA], c.refs[workerA], uidHook)
		}()
		<-enteredLockWait
		cancelStart := time.Now()
		cancel()
		err = <-done
		elapsed := time.Since(cancelStart)
		unlock()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from lock wait, got %v", err)
		}
		if elapsed > 200*time.Millisecond {
			t.Fatalf("lock wait did not exit promptly on cancel: %v", elapsed)
		}
		c.api.mu.Lock()
		writes := len(c.api.cmWritePayloads)
		c.api.mu.Unlock()
		if writes != 0 || c.api.targetData(t)[workerA+".json"] != wantA {
			t.Fatalf("canceled lock wait altered ConfigMap: writes=%d target=%s", writes, c.api.targetData(t)[workerA+".json"])
		}
		if err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerB], c.refs[workerB], c.uidFunc(workerB)); err != nil {
			t.Fatalf("workerB sync after workerA cancel: %v", err)
		}
		if _, err := c.admission.Admit(c.ctx, workerA+".example.internal", c.passwords[workerA], false); err != nil {
			t.Fatalf("Admit workerA with fresh ctx: %v", err)
		}
	})

	t.Run("cancellation during 409 conflict backoff exits promptly without withdrawal", func(t *testing.T) {
		// Clear workerB so SyncBridgeTarget performs a real Update and enters 409 backoff.
		cm := bridgeMust(c.cs.CoreV1().ConfigMaps("agents").Get(c.ctx, bridgeTargetConfigMap, metav1.GetOptions{})).DeepCopy()
		delete(cm.Data, workerB+".json")
		c.api.mu.Lock()
		c.api.cmVersion++
		cm.ResourceVersion = strconv.FormatInt(c.api.cmVersion, 10)
		c.api.mu.Unlock()
		bridgeMust(c.cs.CoreV1().ConfigMaps("agents").Update(c.ctx, cm, metav1.UpdateOptions{}))

		firstConflict := make(chan struct{})
		var once sync.Once
		var nullAttempts atomic.Int32
		c.api.mu.Lock()
		c.api.hook = func(r *http.Request, resource, name string, cmBody *corev1.ConfigMap) (int, runtime.Object) {
			if r.Method == http.MethodPut && resource == "configmaps" && name == bridgeTargetConfigMap && cmBody != nil {
				if cmBody.Data[workerB+".json"] == `{"target":null}` {
					nullAttempts.Add(1)
					return 0, nil
				}
				once.Do(func() { close(firstConflict) })
				return http.StatusConflict, statusObj(apierrors.NewConflict(corev1.Resource("configmaps"), bridgeTargetConfigMap, errors.New("external writer")))
			}
			return 0, nil
		}
		c.api.mu.Unlock()

		cancelCtx, cancel := context.WithCancel(c.ctx)
		done := make(chan error, 1)
		go func() {
			done <- c.client.SyncBridgeTarget(cancelCtx, c.specs[workerB], c.refs[workerB], c.uidFunc(workerB))
		}()
		<-firstConflict
		cancelStart := time.Now()
		cancel()
		err := <-done
		elapsed := time.Since(cancelStart)
		c.api.mu.Lock()
		c.api.hook = nil
		c.api.mu.Unlock()

		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from conflict backoff, got %v", err)
		}
		if elapsed > 200*time.Millisecond {
			t.Fatalf("conflict backoff did not exit promptly on cancel: %v", elapsed)
		}
		if nullAttempts.Load() != 0 {
			t.Fatalf("canceled conflict backoff wrote %d null entries, want 0", nullAttempts.Load())
		}
		if err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerB], c.refs[workerB], c.uidFunc(workerB)); err != nil {
			t.Fatalf("republish workerB: %v", err)
		}
	})

	t.Run("combined error priority: unready Pod plus Service 503 still withdraws", func(t *testing.T) {
		pod := bridgeMust(c.cs.CoreV1().Pods("agents").Get(c.ctx, "pod-01", metav1.GetOptions{})).DeepCopy()
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
		bridgeMust(c.cs.CoreV1().Pods("agents").UpdateStatus(c.ctx, pod, metav1.UpdateOptions{}))

		c.api.mu.Lock()
		c.api.hook = func(r *http.Request, resource, name string, _ *corev1.ConfigMap) (int, runtime.Object) {
			if r.Method == http.MethodGet && resource == "services" && name == workerA {
				return http.StatusServiceUnavailable, statusObj(apierrors.NewServiceUnavailable("transient service read error"))
			}
			return 0, nil
		}
		c.api.mu.Unlock()

		err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerA], c.refs[workerA], c.uidFunc(workerA))
		c.api.mu.Lock()
		c.api.hook = nil
		c.api.mu.Unlock()
		if err == nil {
			t.Fatal("expected error from Service 503")
		}
		if got := c.api.targetData(t)[workerA+".json"]; got != `{"target":null}` {
			t.Fatalf("confirmed unready Pod + Service 503 failed to withdraw: got %s", got)
		}

		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		bridgeMust(c.cs.CoreV1().Pods("agents").UpdateStatus(c.ctx, pod, metav1.UpdateOptions{}))
		if err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerA], c.refs[workerA], c.uidFunc(workerA)); err != nil {
			t.Fatalf("republish workerA: %v", err)
		}
	})

	t.Run("leaf mismatch early withdrawal happens once even when Secret write hits 503", func(t *testing.T) {
		pod := bridgeMust(c.cs.CoreV1().Pods("agents").Get(c.ctx, "pod-01", metav1.GetOptions{})).DeepCopy()
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
		bridgeMust(c.cs.CoreV1().Pods("agents").UpdateStatus(c.ctx, pod, metav1.UpdateOptions{}))
		sec := bridgeMust(c.cs.CoreV1().Secrets("agents").Get(c.ctx, bridgeSecretName(workerA), metav1.GetOptions{})).DeepCopy()
		sec.Annotations[bridgePodUIDKey] = "pod-stale-uid"
		bridgeMust(c.cs.CoreV1().Secrets("agents").Update(c.ctx, sec, metav1.UpdateOptions{}))

		c.api.resetStats()
		var cmGets atomic.Int32
		c.api.mu.Lock()
		c.api.hook = func(r *http.Request, resource, name string, _ *corev1.ConfigMap) (int, runtime.Object) {
			if r.Method == http.MethodGet && resource == "configmaps" && name == bridgeTargetConfigMap {
				cmGets.Add(1)
			}
			if r.Method == http.MethodPut && resource == "secrets" && name == bridgeSecretName(workerA) {
				return http.StatusServiceUnavailable, statusObj(apierrors.NewServiceUnavailable("secret store unavailable"))
			}
			return 0, nil
		}
		c.api.mu.Unlock()

		err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerA], c.refs[workerA], c.uidFunc(workerA))
		c.api.mu.Lock()
		c.api.hook = nil
		c.api.mu.Unlock()
		if err == nil {
			t.Fatal("expected error from Secret update 503")
		}
		if got := c.api.targetData(t)[workerA+".json"]; got != `{"target":null}` {
			t.Fatalf("early leaf-mismatch withdrawal was not retained: got %s", got)
		}
		if cmGets.Load() != 1 {
			t.Fatalf("expected exactly 1 ConfigMap GET for early withdrawal (no duplicate withdrawal pass), got %d", cmGets.Load())
		}
	})

	t.Run("definitive TLS mismatch withdraws and reports tls_probe / target_unavailable", func(t *testing.T) {
		c.mu.Lock()
		origDialB := c.dialMap[workerB+".agents.svc.cluster.local:4601"]
		c.dialMap[workerB+".agents.svc.cluster.local:4601"] = c.dialMap[workerA+".agents.svc.cluster.local:4601"]
		c.mu.Unlock()
		defer func() {
			c.mu.Lock()
			c.dialMap[workerB+".agents.svc.cluster.local:4601"] = origDialB
			c.mu.Unlock()
		}()

		err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerB], c.refs[workerB], c.uidFunc(workerB))
		var checkErr *environment.WorkerCheckError
		if !errors.As(err, &checkErr) || checkErr.Stage != "tls_probe" {
			t.Fatalf("expected tls_probe WorkerCheckError, got %v", err)
		}
		if got := c.api.targetData(t)[workerB+".json"]; got != `{"target":null}` {
			t.Fatalf("mismatched leaf did not withdraw target: %s", got)
		}
		_, admitErr := c.admission.Admit(c.ctx, workerB+".example.internal", c.passwords[workerB], false)
		var failure *usecase.PaseoAdmissionError
		if !errors.As(admitErr, &failure) || failure.Code != usecase.PaseoTargetUnavailable || failure.Stage != "tls_probe" {
			t.Fatalf("expected target_unavailable at tls_probe, got %+v", admitErr)
		}
	})
}

func TestBridgeTargetSerializationSlowProbeFreshnessAndFirstPublish(t *testing.T) {
	t.Run("slow probe and slow background Pod recheck never block other Worker writes", func(t *testing.T) {
		c := newBridgeSyncCluster(t, 2, false)
		workerA := "ctr-000000000001"
		workerB := "ctr-000000000002"

		probeEntered := make(chan struct{})
		probeRelease := make(chan struct{})
		c.mu.Lock()
		c.dialHook = func(dctx context.Context, network, address string, next func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
			if address == workerA+".agents.svc.cluster.local:4601" {
				close(probeEntered)
				select {
				case <-probeRelease:
				case <-dctx.Done():
					return nil, dctx.Err()
				}
			}
			return next(dctx, network, address)
		}
		c.mu.Unlock()

		doneA := make(chan error, 1)
		go func() {
			doneA <- c.client.SyncBridgeTarget(c.ctx, c.specs[workerA], c.refs[workerA], c.uidFunc(workerA))
		}()
		<-probeEntered

		// While workerA is blocked inside its mTLS probe, workerB publishes and withdraws freely.
		start := time.Now()
		if err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerB], c.refs[workerB], c.uidFunc(workerB)); err != nil {
			t.Fatalf("workerB publish blocked by workerA slow probe: %v", err)
		}
		if err := c.client.ClearBridgeTarget(c.ctx, workerB); err != nil {
			t.Fatalf("workerB withdraw blocked by workerA slow probe: %v", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("workerB writes took %v while workerA probed", elapsed)
		}
		close(probeRelease)
		if err := <-doneA; err != nil {
			t.Fatalf("workerA publish: %v", err)
		}
		c.mu.Lock()
		c.dialHook = nil
		c.mu.Unlock()

		// Deterministic freshness check 1: real Kubernetes Pod replacement while waiting on lock
		// (even when in-memory runtimeUID has not updated yet) is caught by confirmBridgePodFresh
		// OUTSIDE the global lock, and a slow confirmBridgePodFresh does NOT block ClearBridgeTarget!
		unlock, _, err := c.client.lockBridgePublication(c.ctx)
		if err != nil {
			t.Fatal(err)
		}
		var uidCalls atomic.Int32
		readyForLock := make(chan struct{})
		uidHook := func() string {
			if uidCalls.Add(1) == 2 {
				close(readyForLock)
			}
			return c.uidFunc(workerB)()
		}
		recheckStarted := make(chan struct{})
		recheckRelease := make(chan struct{})
		var recheckOnce sync.Once
		var sawInitialPodLists atomic.Int32
		c.api.mu.Lock()
		c.api.hook = func(r *http.Request, resource, _ string, _ *corev1.ConfigMap) (int, runtime.Object) {
			if r.Method == http.MethodGet && resource == "pods" && r.URL.Query().Get("labelSelector") == LabelWorker+"="+workerB {
				// 1st list: prepareBridgePod, 2nd list: verifyBridgeTargetEvidence, 3rd list: confirmBridgePodFresh!
				if sawInitialPodLists.Add(1) == 3 {
					recheckOnce.Do(func() { close(recheckStarted) })
					<-recheckRelease
				}
			}
			return 0, nil
		}
		c.api.mu.Unlock()

		staleDone := make(chan error, 1)
		go func() {
			staleDone <- c.client.SyncBridgeTarget(c.ctx, c.specs[workerB], c.refs[workerB], uidHook)
		}()
		<-readyForLock
		// Replace the actual K8s Pod UID while workerB is waiting for the write lock (keep runtimeUID="pod-02"!).
		oldPod := bridgeMust(c.cs.CoreV1().Pods("agents").Get(c.ctx, "pod-02", metav1.GetOptions{})).DeepCopy()
		if err := c.cs.CoreV1().Pods("agents").Delete(c.ctx, "pod-02", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		newPod := oldPod.DeepCopy()
		newPod.Name = "pod-02-new"
		newPod.UID = "pod-02-new"
		bridgeMust(c.cs.CoreV1().Pods("agents").Create(c.ctx, newPod, metav1.CreateOptions{}))
		unlock()

		// Wait until workerB enters confirmBridgePodFresh, then prove ClearBridgeTarget for workerA
		// does NOT block while confirmBridgePodFresh is parked (proving Pod LIST runs outside global lock).
		<-recheckStarted
		clearStart := time.Now()
		if err := c.client.ClearBridgeTarget(c.ctx, workerA); err != nil {
			t.Fatalf("ClearBridgeTarget blocked by slow confirmBridgePodFresh: %v", err)
		}
		if time.Since(clearStart) > 300*time.Millisecond {
			t.Fatalf("ClearBridgeTarget took %v during slow Pod recheck", time.Since(clearStart))
		}
		close(recheckRelease)
		c.api.mu.Lock()
		c.api.hook = nil
		c.api.mu.Unlock()

		if err := <-staleDone; !errors.Is(err, environment.ErrBridgeTargetChanged) {
			t.Fatalf("expected ErrBridgeTargetChanged when K8s Pod replaced during lock wait, got %v", err)
		}
		if got := c.api.targetData(t)[workerB+".json"]; got != `{"target":null}` {
			t.Fatalf("stale pod-02 was written after K8s Pod replacement: %s", got)
		}
	})

	t.Run("runtimeUID change during in-flight ConfigMap GET inside lock blocks stale write", func(t *testing.T) {
		c := newBridgeSyncCluster(t, 1, false)
		workerA := "ctr-000000000001"
		var mutated atomic.Bool
		c.api.mu.Lock()
		c.api.hook = func(r *http.Request, resource, name string, _ *corev1.ConfigMap) (int, runtime.Object) {
			if r.Method == http.MethodGet && resource == "configmaps" && name == bridgeTargetConfigMap && !mutated.Swap(true) {
				// Mutate in-memory WorkerOps UID WHILE ConfigMap GET is in flight inside the write lock.
				c.mu.Lock()
				c.runtimeUID[workerA] = "pod-01-replaced"
				c.mu.Unlock()
			}
			return 0, nil
		}
		c.api.mu.Unlock()

		err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerA], c.refs[workerA], c.uidFunc(workerA))
		c.api.mu.Lock()
		c.api.hook = nil
		c.api.mu.Unlock()
		if !errors.Is(err, errBridgePodChanged) {
			t.Fatalf("expected errBridgePodChanged when runtimeUID changed during ConfigMap GET, got %v", err)
		}
		if got := c.api.targetData(t)[workerA+".json"]; strings.Contains(got, `"podUid":"pod-01"`) {
			t.Fatalf("stale pod-01 published despite runtimeUID change during ConfigMap GET: %s", got)
		}
	})

	t.Run("12 Workers simultaneous first publish converges in one cycle with zero internal conflicts", func(t *testing.T) {
		const count = 12
		c := newBridgeSyncCluster(t, count, false)
		c.api.resetStats()

		if err := c.reconciler.ReconcileOnce(c.ctx); err != nil {
			t.Fatalf("first ReconcileOnce: %v", err)
		}
		c.api.mu.Lock()
		conflicts := c.api.cmConflicts
		creates := c.api.cmCreates
		updates := c.api.cmUpdates
		c.api.mu.Unlock()
		if conflicts != 0 {
			t.Fatalf("first publish produced %d internal ConfigMap conflicts, want 0", conflicts)
		}
		if creates != 1 || updates != count-1 {
			t.Fatalf("first publish writes: creates=%d updates=%d, want 1 and %d", creates, updates, count-1)
		}
		data := c.api.targetData(t)
		for i := 0; i < count; i++ {
			id := fmt.Sprintf("ctr-%012x", i+1)
			want := bridgeTargetJSON(targetForPod(fmt.Sprintf("pod-%02d", i+1), id+".agents.svc.cluster.local"))
			if data[id+".json"] != want {
				t.Fatalf("worker %s target = %s, want %s", id, data[id+".json"], want)
			}
		}

		// Second steady-state cycle: probes still run for all 12 Workers, zero ConfigMap Updates.
		c.api.resetStats()
		c.mu.Lock()
		c.probeHits = make(map[string]int)
		c.mu.Unlock()
		if err := c.reconciler.ReconcileOnce(c.ctx); err != nil {
			t.Fatalf("steady-state ReconcileOnce: %v", err)
		}
		c.api.mu.Lock()
		steadyUpdates := c.api.cmUpdates + c.api.cmCreates
		c.api.mu.Unlock()
		if steadyUpdates != 0 {
			t.Fatalf("steady-state cycle performed %d ConfigMap writes, want 0", steadyUpdates)
		}
		c.mu.Lock()
		for i := 0; i < count; i++ {
			id := fmt.Sprintf("ctr-%012x", i+1)
			if c.probeHits[id] == 0 {
				c.mu.Unlock()
				t.Fatalf("steady-state cycle skipped health probe for %s", id)
			}
		}
		c.mu.Unlock()
	})
}

func TestReconcileSteadyStateReadCountDeduplication(t *testing.T) {
	for _, tc := range []struct {
		name      string
		layout    string
		wantTotal int // 6 + M + 2P (M=1; v2 P=3 -> 13, v1 P=4 -> 15)
	}{
		{name: "v2 codex+omp (P=3, M=1)", layout: environment.StorageLayoutV2, wantTotal: 13},
		{name: "v1 codex+omp (P=4, M=1)", layout: environment.StorageLayoutLegacy, wantTotal: 15},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cs := fake.NewSimpleClientset()
			api := newBridgeCASAPIServer(t, cs)
			client := bridgeMust(NewClient(api.server.URL, ClientAuth{BearerToken: "fixture"}, "", "agents"))

			spec := bothAgentSpec()
			spec.ContainerID = "ctr-000000000001"
			spec.Name = spec.ContainerID
			spec.SecretRefs[0].SecretName = spec.ContainerID + "-paseo-password"
			spec.StorageLayoutVersion = tc.layout
			if tc.layout == environment.StorageLayoutV2 {
				spec.Bridge = &environment.BridgeWorker{
					WorkerURL:           "wss://paseo-central.example.internal:6767/ws",
					WorkerHost:          spec.ContainerID + ".example.internal",
					WorkerTLSServerName: "paseo-workerops.example.internal",
				}
				client.bridge = &bridgeTrust{}
			}
			models := []byte("providers: {}\n")
			spec.OMP.ConfigSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(spec.OMP.ConfigYAML)))
			spec.OMP.ModelsSHA256 = fmt.Sprintf("%x", sha256.Sum256(models))
			modelsStore := bridgeMust(NewOMPSecrets(&Client{clientset: cs, namespace: "agents"}))
			bridgeMust(modelsStore.EnsureInstanceModels(ctx, spec.ContainerID, models))

			refs := bridgeMust((&Client{clientset: cs, namespace: "agents", bridge: client.bridge}).Provision(ctx, spec))
			spec.ExistingRefs = &refs

			api.resetStats()
			res, err := client.Reconcile(ctx, spec)
			if err != nil {
				t.Fatalf("steady-state Reconcile: %v", err)
			}
			if res.Changed {
				t.Fatal("steady-state Reconcile reported Changed=true")
			}
			api.mu.Lock()
			total := 0
			counts := make(map[string]int, len(api.getCounts))
			for k, v := range api.getCounts {
				counts[k] = v
				total += v
			}
			api.mu.Unlock()
			if total != tc.wantTotal {
				t.Fatalf("steady-state Reconcile GET count = %d (%v), want %d", total, counts, tc.wantTotal)
			}

			// Verify drift repair still works when ConfigMap drifts.
			cm := bridgeMust(cs.CoreV1().ConfigMaps("agents").Get(ctx, refs.ConfigMap, metav1.GetOptions{})).DeepCopy()
			cm.Data["model-catalog.json"] = `{"drifted":true}`
			bridgeMust(cs.CoreV1().ConfigMaps("agents").Update(ctx, cm, metav1.UpdateOptions{}))
			res, err = client.Reconcile(ctx, spec)
			if err != nil || !res.Changed || !res.ConfigMapChanged {
				t.Fatalf("drifted ConfigMap reconcile = %+v, err=%v", res, err)
			}

			// Verify missing PVC is still caught.
			if err := cs.CoreV1().PersistentVolumeClaims("agents").Delete(ctx, refs.VolumeClaims["workspace"], metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := client.Reconcile(ctx, spec); !errors.Is(err, environment.ErrObjectNotFound) {
				t.Fatalf("missing PVC reconcile err = %v, want ErrObjectNotFound", err)
			}
		})
	}
}

func TestBridgeTrafficBudgetIsolation(t *testing.T) {
	c := newBridgeSyncCluster(t, 2, true)
	workerA := "ctr-000000000001"

	congestedLifecycle := bridgeMust(kubernetes.NewForConfig(&rest.Config{Host: c.api.server.URL, QPS: 0.25, Burst: 1}))
	if !congestedLifecycle.CoreV1().RESTClient().GetRateLimiter().TryAccept() {
		t.Fatal("could not drain congested lifecycle limiter")
	}
	congestedBackground := bridgeMust(kubernetes.NewForConfig(&rest.Config{Host: c.api.server.URL, QPS: 0.25, Burst: 1}))
	if !congestedBackground.CoreV1().RESTClient().GetRateLimiter().TryAccept() {
		t.Fatal("could not drain congested background limiter")
	}
	c.client.clientset = congestedLifecycle
	c.client.bridgeReads = congestedBackground

	// Foreground cold admission uses bridgeAdmission and completes well inside 8s.
	admitCtx, cancel := context.WithTimeout(c.ctx, 800*time.Millisecond)
	defer cancel()
	lease, err := c.admission.Admit(admitCtx, workerA+".example.internal", c.passwords[workerA], false)
	if err != nil || lease.Target.PodUID != "pod-01" {
		t.Fatalf("cold admission blocked by exhausted lifecycle/background budgets: target=%+v err=%v", lease.Target, err)
	}

	// Confirm lifecycle ReadPaseoPassword stays on lifecycle bucket.
	lifeCtx, lifeCancel := context.WithTimeout(c.ctx, 200*time.Millisecond)
	defer lifeCancel()
	if _, err := c.client.ReadPaseoPassword(lifeCtx, workerA); err == nil {
		t.Fatal("expected lifecycle ReadPaseoPassword to use congested lifecycle bucket, not admission bucket")
	}

	// Confirm Custom history ReadPaseoHistoryPasswordGeneration stays on background bucket.
	histCtx, histCancel := context.WithTimeout(c.ctx, 200*time.Millisecond)
	defer histCancel()
	if _, err := c.client.ReadPaseoHistoryPasswordGeneration(histCtx, workerA); err == nil {
		t.Fatal("expected history password check to use congested background bucket, not admission bucket")
	}
}
