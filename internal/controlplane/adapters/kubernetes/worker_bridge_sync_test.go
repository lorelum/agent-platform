package k8s

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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
	"k8s.io/client-go/kubernetes/fake"
	kubescheme "k8s.io/client-go/kubernetes/scheme"
	kubeapps "k8s.io/client-go/kubernetes/typed/apps/v1"
	kubecore "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
)

// bridgeCASAPIServer wraps a fake.Clientset behind a real HTTP server that
// enforces strict ConfigMap resourceVersion CAS (HTTP 409 Conflict) and rejects
// unexpected mutations loudly so tests cannot pass via silent no-ops.
type bridgeCASAPIServer struct {
	cs     *fake.Clientset
	server *httptest.Server

	mu                     sync.Mutex
	cmVersion              int64
	cmWritePayloads        []map[string]string
	cmConflicts            int
	cmUpdates             int
	cmCreates             int
	cmGets                int
	podLists              int
	getCounts             map[string]int
	allowRestartMutations bool
	hook                   func(w http.ResponseWriter, r *http.Request, resource, name string, cmBody *corev1.ConfigMap) (handled bool)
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

func writeStatusError(w http.ResponseWriter, statusErr *apierrors.StatusError) {
	st := statusErr.Status()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(int(st.Code))
	_ = json.NewEncoder(w).Encode(&st)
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
	if r.Method == http.MethodGet {
		if name != "" {
			s.getCounts[resource]++
			if resource == "configmaps" && name == bridgeTargetConfigMap {
				s.cmGets++
			}
		} else if resource == "pods" {
			s.podLists++
		}
	}
	hook := s.hook
	allowRestart := s.allowRestartMutations
	s.mu.Unlock()

	if hook != nil && hook(w, r, resource, name, cmBody) {
		return
	}

	var obj runtime.Object
	var err error
	switch resource {
	case "deployments":
		switch r.Method {
		case http.MethodGet:
			if name == "" {
				obj, err = s.cs.AppsV1().Deployments("agents").List(ctx, opts)
			} else {
				obj, err = s.cs.AppsV1().Deployments("agents").Get(ctx, name, metav1.GetOptions{})
			}
		case http.MethodPut:
			if !allowRestart {
				err = fmt.Errorf("unexpected deployment write %s %s", r.Method, name)
			} else {
				var dep appsv1.Deployment
				if _, _, decErr := kubescheme.Codecs.UniversalDeserializer().Decode(rawBody, nil, &dep); decErr != nil {
					err = decErr
				} else {
					obj, err = s.cs.AppsV1().Deployments("agents").Update(ctx, &dep, metav1.UpdateOptions{})
				}
			}
		default:
			err = fmt.Errorf("unexpected deployment write %s %s", r.Method, name)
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
		case http.MethodDelete:
			if !allowRestart {
				err = fmt.Errorf("unexpected secret method %s %s", r.Method, name)
			} else {
				err = s.cs.CoreV1().Secrets("agents").Delete(ctx, name, metav1.DeleteOptions{})
				obj = &metav1.Status{Status: metav1.StatusSuccess}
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
			writeStatusError(w, statusErr)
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
	s.cmGets = 0
	s.podLists = 0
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

// recordingBridgeClient transparently delegates every call to the real *Client
// while recording per-Worker Reconcile, SyncBridgeTarget, and history verify
// counts so capacity tests cannot confuse foreground Admit probes with periodic
// sync completion or guess whether long-poll requests actually parked.
type recordingBridgeClient struct {
	*Client
	mu                 sync.Mutex
	reconcileOK        map[string]int
	reconcileErrs      map[string]int
	syncOK             map[string]int
	syncErrs           map[string]int
	historyVerifyCalls map[string]int
}

func newRecordingBridgeClient(c *Client) *recordingBridgeClient {
	return &recordingBridgeClient{
		Client:             c,
		reconcileOK:        make(map[string]int),
		reconcileErrs:      make(map[string]int),
		syncOK:             make(map[string]int),
		syncErrs:           make(map[string]int),
		historyVerifyCalls: make(map[string]int),
	}
}

func (r *recordingBridgeClient) Reconcile(ctx context.Context, spec environment.WorkerSpec) (environment.ReconcileResult, error) {
	res, err := r.Client.Reconcile(ctx, spec)
	r.mu.Lock()
	if err == nil {
		r.reconcileOK[spec.ContainerID]++
	} else {
		r.reconcileErrs[spec.ContainerID]++
	}
	r.mu.Unlock()
	return res, err
}

func (r *recordingBridgeClient) SyncBridgeTarget(ctx context.Context, spec environment.WorkerSpec, refs environment.ObjectRefs, uid func() string) error {
	err := r.Client.SyncBridgeTarget(ctx, spec, refs, uid)
	r.mu.Lock()
	if err == nil {
		r.syncOK[refs.ContainerID]++
	} else {
		r.syncErrs[refs.ContainerID]++
	}
	r.mu.Unlock()
	return err
}

func (r *recordingBridgeClient) VerifyPaseoHistoryTarget(ctx context.Context, id string, stored environment.K8sRefs, uid string) error {
	r.mu.Lock()
	r.historyVerifyCalls[id]++
	r.mu.Unlock()
	return r.Client.VerifyPaseoHistoryTarget(ctx, id, stored, uid)
}

func (r *recordingBridgeClient) resetCycle() {
	r.mu.Lock()
	r.reconcileOK = make(map[string]int)
	r.reconcileErrs = make(map[string]int)
	r.syncOK = make(map[string]int)
	r.syncErrs = make(map[string]int)
	r.mu.Unlock()
}

type bridgeSyncCluster struct {
	t          *testing.T
	ctx        context.Context
	cs         *fake.Clientset
	api        *bridgeCASAPIServer
	client     *Client
	recorder   *recordingBridgeClient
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
	recorder := newRecordingBridgeClient(client)

	c := &bridgeSyncCluster{
		t:          t,
		ctx:        ctx,
		cs:         cs,
		api:        api,
		client:     client,
		recorder:   recorder,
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
	// Keep the watch on the same API while lifecycle tests swap client.clientset.
	tokenClient := &Client{clientset: client.clientset, namespace: client.namespace}
	tokens := bridgeMust(NewIPCTokenSource(tokenClient))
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

	env := environment.NewService(store, recorder, client, registrar, "agents", logger)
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
	c.admission = bridgeMust(usecase.NewPaseoAdmission(ctx, env, store, recorder, "example.internal", "agents"))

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
	if withOMP {
		spec.ExistingRefs = &refs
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

func (c *bridgeSyncCluster) clearTargetEntry(id string) {
	c.t.Helper()
	cm := bridgeMust(c.cs.CoreV1().ConfigMaps("agents").Get(c.ctx, bridgeTargetConfigMap, metav1.GetOptions{})).DeepCopy()
	delete(cm.Data, id+".json")
	c.api.mu.Lock()
	c.api.cmVersion++
	cm.ResourceVersion = strconv.FormatInt(c.api.cmVersion, 10)
	c.api.mu.Unlock()
	bridgeMust(c.cs.CoreV1().ConfigMaps("agents").Update(c.ctx, cm, metav1.UpdateOptions{}))
}

func issueCustomWindowLeaf(t *testing.T, trust *bridgeTrust, uid, dns string, notBefore, notAfter time.Time) map[string][]byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	identity := &url.URL{Scheme: "spiffe", Host: "agent-platform", Path: "/worker-bridge/worker/" + uid}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{dns},
		URIs:         []*url.URL{identity},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, trust.issuer, key.Public(), trust.signer)
	if err != nil {
		t.Fatal(err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return map[string][]byte{
		bridgeCertKey:    append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: trust.issuer.Raw})...),
		bridgePrivateKey: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}),
		bridgeClientCA:   trust.clientCAPEM,
	}
}

func waitStage(t *testing.T, stage <-chan struct{}, done <-chan error, label string) {
	t.Helper()
	select {
	case <-stage:
	case err := <-done:
		t.Fatalf("operation exited before reaching %s: %v", label, err)
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func waitDone(t *testing.T, done <-chan error, label string) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s to finish", label)
		return nil
	}
}

// throttledCoreClient throttles CoreV1 Services reads via a real client-go
// RateLimiter while keeping ConfigMaps writable so any bogus clearBridgeOnError
// write during a CoreV1 throttle failure would succeed and be caught.
type throttledCoreClient struct {
	kubernetes.Interface
	core kubecore.CoreV1Interface
}

func (t throttledCoreClient) CoreV1() kubecore.CoreV1Interface { return t.core }

type throttledCoreV1 struct {
	kubecore.CoreV1Interface
	throttledServices kubecore.CoreV1Interface
}

func (t throttledCoreV1) Services(ns string) kubecore.ServiceInterface {
	return t.throttledServices.Services(ns)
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
			c.api.hook = func(w http.ResponseWriter, r *http.Request, resource, name string, _ *corev1.ConfigMap) bool {
				if r.Method == http.MethodGet && resource == "services" && name == workerA {
					writeStatusError(w, tc.err)
					return true
				}
				return false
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

	t.Run("leaf certificate renewal recovery on unready Pod and expired-vs-renewal issuer failure matrix", func(t *testing.T) {
		origLeafSec := bridgeMust(c.cs.CoreV1().Secrets("agents").Get(c.ctx, bridgeSecretName(workerA), metav1.GetOptions{})).DeepCopy()
		origPod := bridgeMust(c.cs.CoreV1().Pods("agents").Get(c.ctx, "pod-01", metav1.GetOptions{})).DeepCopy()
		origDep := bridgeMust(c.cs.AppsV1().Deployments("agents").Get(c.ctx, workerA, metav1.GetOptions{})).DeepCopy()
		origIssuerNotAfter := c.client.bridge.issuer.NotAfter
		dnsA := workerA + ".agents.svc.cluster.local"
		defer func() {
			c.client.bridge.issuer.NotAfter = origIssuerNotAfter
			c.api.mu.Lock()
			c.api.allowRestartMutations = false
			c.api.mu.Unlock()
			if _, err := c.cs.CoreV1().Secrets("agents").Update(c.ctx, origLeafSec, metav1.UpdateOptions{}); apierrors.IsNotFound(err) {
				bridgeMust(c.cs.CoreV1().Secrets("agents").Create(c.ctx, origLeafSec, metav1.CreateOptions{}))
			}
			bridgeMust(c.cs.CoreV1().Pods("agents").UpdateStatus(c.ctx, origPod, metav1.UpdateOptions{}))
			bridgeMust(c.cs.AppsV1().Deployments("agents").Update(c.ctx, origDep, metav1.UpdateOptions{}))
			_ = c.client.SyncBridgeTarget(c.ctx, c.specs[workerA], c.refs[workerA], c.uidFunc(workerA))
		}()

		// 1. Ready Pod + still-valid leaf inside advance renewal window + CP issuer cannot issue -> preserve target.
		nearExpiry := issueCustomWindowLeaf(t, c.client.bridge, "pod-01", dnsA, time.Now().Add(-time.Hour), time.Now().Add(2*time.Hour))
		sec := origLeafSec.DeepCopy()
		sec.Data = nearExpiry
		bridgeMust(c.cs.CoreV1().Secrets("agents").Update(c.ctx, sec, metav1.UpdateOptions{}))
		c.client.bridge.issuer.NotAfter = time.Now().Add(time.Hour)
		c.api.resetStats()
		if err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerA], c.refs[workerA], c.uidFunc(workerA)); !errors.Is(err, environment.ErrInvalidSpec) {
			t.Fatalf("still-valid leaf in renewal window with expiring CA: err = %v, want ErrInvalidSpec", err)
		}
		if got := c.api.targetData(t)[workerA+".json"]; got != wantA {
			t.Fatalf("still-valid leaf inside renewal window must preserve target when issuer cannot issue: got %s", got)
		}
		c.api.mu.Lock()
		writes := len(c.api.cmWritePayloads)
		c.api.mu.Unlock()
		if writes != 0 {
			t.Fatalf("still-valid leaf renewal preservation wrote ConfigMap %d times, want 0", writes)
		}

		// 2. Ready Pod + ALREADY EXPIRED leaf + CP issuer cannot issue -> MUST withdraw target.
		expiredLeaf := issueCustomWindowLeaf(t, c.client.bridge, "pod-01", dnsA, time.Now().Add(-30*time.Minute), time.Now().Add(-time.Minute))
		sec = origLeafSec.DeepCopy()
		sec.Data = expiredLeaf
		bridgeMust(c.cs.CoreV1().Secrets("agents").Update(c.ctx, sec, metav1.UpdateOptions{}))
		if err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerA], c.refs[workerA], c.uidFunc(workerA)); !errors.Is(err, environment.ErrInvalidSpec) {
			t.Fatalf("expired leaf with expiring CA: err = %v, want ErrInvalidSpec", err)
		}
		if got := c.api.targetData(t)[workerA+".json"]; got != `{"target":null}` {
			t.Fatalf("expired leaf must withdraw target even when CP issuer cannot issue: got %s", got)
		}

		// 3. Ready Pod + still-valid leaf inside advance renewal window + valid issuer +
		// Restart pre-flight Password GET 503 -> returns error and preserves healthy target.
		c.client.bridge.issuer.NotAfter = origIssuerNotAfter
		// Restore healthy target before testing Restart pre-flight failure contrast.
		cmRestore := bridgeMust(c.cs.CoreV1().ConfigMaps("agents").Get(c.ctx, bridgeTargetConfigMap, metav1.GetOptions{})).DeepCopy()
		cmRestore.Data[workerA+".json"] = wantA
		c.api.mu.Lock()
		c.api.cmVersion++
		cmRestore.ResourceVersion = strconv.FormatInt(c.api.cmVersion, 10)
		c.api.mu.Unlock()
		bridgeMust(c.cs.CoreV1().ConfigMaps("agents").Update(c.ctx, cmRestore, metav1.UpdateOptions{}))

		sec = origLeafSec.DeepCopy()
		sec.Data = nearExpiry
		bridgeMust(c.cs.CoreV1().Secrets("agents").Update(c.ctx, sec, metav1.UpdateOptions{}))
		c.api.resetStats()
		c.api.mu.Lock()
		c.api.hook = func(w http.ResponseWriter, r *http.Request, resource, name string, _ *corev1.ConfigMap) bool {
			if r.Method == http.MethodGet && resource == "secrets" && name == passwordSecretName(workerA) {
				writeStatusError(w, apierrors.NewServiceUnavailable("password read failed in Restart"))
				return true
			}
			return false
		}
		c.api.mu.Unlock()
		if err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerA], c.refs[workerA], c.uidFunc(workerA)); err == nil {
			t.Fatal("advance renewal with Restart Password GET 503: expected error")
		}
		if got := c.api.targetData(t)[workerA+".json"]; got != wantA {
			t.Fatalf("healthy advance renewal Restart pre-flight 503 must preserve target: got %s", got)
		}
		c.api.mu.Lock()
		writes = len(c.api.cmWritePayloads)
		c.api.mu.Unlock()
		if writes != 0 {
			t.Fatalf("healthy advance renewal Restart pre-flight 503 wrote ConfigMap %d times, want 0", writes)
		}

		// 4. Ready Pod + ALREADY EXPIRED leaf + valid issuer + same Restart pre-flight Password GET 503 ->
		// MUST withdraw the expired target before Restart fails.
		sec = origLeafSec.DeepCopy()
		sec.Data = expiredLeaf
		bridgeMust(c.cs.CoreV1().Secrets("agents").Update(c.ctx, sec, metav1.UpdateOptions{}))
		if err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerA], c.refs[workerA], c.uidFunc(workerA)); err == nil {
			t.Fatal("expired leaf with Restart Password GET 503: expected error")
		}
		c.api.mu.Lock()
		c.api.hook = nil
		c.api.mu.Unlock()
		if got := c.api.targetData(t)[workerA+".json"]; got != `{"target":null}` {
			t.Fatalf("expired leaf with Restart pre-flight 503 must still withdraw target: got %s", got)
		}

		// 5. Unready Pod + expired leaf + valid CP issuer -> MUST invoke Restart recovery (not merely withdraw).
		unready := origPod.DeepCopy()
		unready.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
		bridgeMust(c.cs.CoreV1().Pods("agents").UpdateStatus(c.ctx, unready, metav1.UpdateOptions{}))
		c.api.mu.Lock()
		c.api.allowRestartMutations = true
		c.api.mu.Unlock()
		if err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerA], c.refs[workerA], c.uidFunc(workerA)); err != nil {
			t.Fatalf("unready Pod with expired leaf and valid issuer should trigger Restart, got err: %v", err)
		}
		depAfter := bridgeMust(c.cs.AppsV1().Deployments("agents").Get(c.ctx, workerA, metav1.GetOptions{}))
		if depAfter.Spec.Template.Annotations["agentplatform.io/restarted-at"] == "" {
			t.Fatal("unready Pod with expired leaf did not trigger Restart recovery")
		}
	})

	t.Run("lifecycle main-client real fault matrix through ReconcileOnce preserves healthy targets", func(t *testing.T) {
		origClientset := c.client.clientset
		defer func() {
			c.client.clientset = origClientset
			c.api.mu.Lock()
			c.api.hook = nil
			c.api.mu.Unlock()
		}()

		for _, tc := range []struct {
			name  string
			setup func(t *testing.T)
		}{
			{
				name: "AppsV1 client-go rate-limiter deadline",
				setup: func(t *testing.T) {
					congestedApps := bridgeMust(kubeapps.NewForConfig(&rest.Config{Host: c.api.server.URL, QPS: 0.01, Burst: 1}))
					if !congestedApps.RESTClient().GetRateLimiter().TryAccept() {
						t.Fatal("could not drain AppsV1 burst")
					}
					c.client.clientset = bridgeFixtureAppsClient{Interface: origClientset, apps: congestedApps}
				},
			},
			{
				name: "CoreV1 client-go rate-limiter deadline",
				setup: func(t *testing.T) {
					congestedCore := bridgeMust(kubecore.NewForConfig(&rest.Config{Host: c.api.server.URL, QPS: 0.01, Burst: 1}))
					if !congestedCore.RESTClient().GetRateLimiter().TryAccept() {
						t.Fatal("could not drain CoreV1 burst")
					}
					// Only Services GET is throttled; ConfigMaps remain writable so any bogus clearBridgeOnError would succeed.
					c.client.clientset = throttledCoreClient{
						Interface: origClientset,
						core:      throttledCoreV1{CoreV1Interface: origClientset.CoreV1(), throttledServices: congestedCore},
					}
				},
			},
			{
				name: "lifecycle Reconcile API 429",
				setup: func(t *testing.T) {
					c.api.mu.Lock()
					c.api.hook = func(w http.ResponseWriter, r *http.Request, resource, name string, _ *corev1.ConfigMap) bool {
						if r.Method == http.MethodGet && resource == "deployments" && name == workerA {
							writeStatusError(w, apierrors.NewTooManyRequests("throttled", 1))
							return true
						}
						return false
					}
					c.api.mu.Unlock()
				},
			},
			{
				name: "lifecycle Reconcile API 503",
				setup: func(t *testing.T) {
					c.api.mu.Lock()
					c.api.hook = func(w http.ResponseWriter, r *http.Request, resource, name string, _ *corev1.ConfigMap) bool {
						if r.Method == http.MethodGet && resource == "deployments" && name == workerA {
							writeStatusError(w, apierrors.NewServiceUnavailable("busy"))
							return true
						}
						return false
					}
					c.api.mu.Unlock()
				},
			},
			{
				name: "lifecycle Reconcile transient TCP reset",
				setup: func(t *testing.T) {
					c.api.mu.Lock()
					c.api.hook = func(w http.ResponseWriter, r *http.Request, resource, name string, _ *corev1.ConfigMap) bool {
						if r.Method == http.MethodGet && resource == "deployments" && name == workerA {
							if hj, ok := w.(http.Hijacker); ok {
								if conn, _, err := hj.Hijack(); err == nil {
									_ = conn.Close()
									return true
								}
							}
						}
						return false
					}
					c.api.mu.Unlock()
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c.client.clientset = origClientset
				c.api.mu.Lock()
				c.api.hook = nil
				c.api.mu.Unlock()
				c.api.resetStats()
				c.recorder.resetCycle()
				tc.setup(t)

				_ = c.reconciler.ReconcileOnce(c.ctx)
				c.client.clientset = origClientset
				c.api.mu.Lock()
				c.api.hook = nil
				c.api.mu.Unlock()

				c.recorder.mu.Lock()
				reconcileErrA := c.recorder.reconcileErrs[workerA]
				c.recorder.mu.Unlock()
				if reconcileErrA == 0 {
					t.Fatalf("%s: expected operator.Reconcile error for %s", tc.name, workerA)
				}
				c.api.mu.Lock()
				writes := len(c.api.cmWritePayloads)
				c.api.mu.Unlock()
				if writes != 0 {
					t.Fatalf("%s triggered %d ConfigMap writes, want 0", tc.name, writes)
				}
				if got := c.api.targetData(t)[workerA+".json"]; got != wantA {
					t.Fatalf("%s withdrew healthy target: %s", tc.name, got)
				}
				if lease, err := c.admission.Admit(c.ctx, workerA+".example.internal", c.passwords[workerA], false); err != nil || lease.Target.PodUID != "pod-01" {
					t.Fatalf("Admit after %s: target=%+v err=%v", tc.name, lease.Target, err)
				}
			})
		}

		// Contrast: confirmed missing PVC when withdrawal write itself hits 503
		// preserves existing fail-closed transition to failed / object_missing.
		t.Run("missing PVC with withdrawal 503 still fails closed without pretending success", func(t *testing.T) {
			pvcName := c.refs[workerB].VolumeClaims["workspace"]
			savedPVC := bridgeMust(c.cs.CoreV1().PersistentVolumeClaims("agents").Get(c.ctx, pvcName, metav1.GetOptions{})).DeepCopy()
			if err := c.cs.CoreV1().PersistentVolumeClaims("agents").Delete(c.ctx, pvcName, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			defer func() {
				c.api.mu.Lock()
				c.api.hook = nil
				c.api.mu.Unlock()
				_, _ = c.cs.CoreV1().PersistentVolumeClaims("agents").Create(c.ctx, savedPVC, metav1.CreateOptions{})
				_ = c.store.SetContainerStatus(c.ctx, workerB, environment.StatusRunning)
			}()
			var withdrawalAttempted atomic.Int32
			c.api.mu.Lock()
			c.api.hook = func(w http.ResponseWriter, r *http.Request, resource, name string, cmBody *corev1.ConfigMap) bool {
				if r.Method == http.MethodPut && resource == "configmaps" && name == bridgeTargetConfigMap && cmBody != nil && cmBody.Data[workerB+".json"] == `{"target":null}` {
					withdrawalAttempted.Add(1)
					writeStatusError(w, apierrors.NewServiceUnavailable("cm write failed"))
					return true
				}
				return false
			}
			c.api.mu.Unlock()

			if err := c.reconciler.ReconcileOnce(c.ctx); err != nil {
				t.Fatalf("ReconcileOnce: %v", err)
			}
			if withdrawalAttempted.Load() == 0 {
				t.Fatal("expected withdrawal write attempt on missing PVC")
			}
			ctr := bridgeMust(c.store.GetContainer(c.ctx, workerB))
			if ctr.Status != "failed" || ctr.FailureReason != environment.FailureReasonObjectMissing {
				t.Fatalf("missing PVC container state = (%q, %q), want (failed, %q)", ctr.Status, ctr.FailureReason, environment.FailureReasonObjectMissing)
			}
			// Even with stale ConfigMap entry after failed withdrawal, Admit rejects non-running Worker fail-closed.
			if _, err := c.admission.Admit(c.ctx, workerB+".example.internal", c.passwords[workerB], false); err == nil {
				t.Fatal("Admit must reject failed Worker even when withdrawal write failed")
			}
		})
	})

	t.Run("409 conflict exhaustion on real publish Update does not repeat mTLS probe or write null", func(t *testing.T) {
		c.clearTargetEntry(workerB)
		c.api.resetStats()
		c.mu.Lock()
		c.probeHits[workerB] = 0
		c.mu.Unlock()
		var publishConflicts, nullAttempts atomic.Int32
		c.api.mu.Lock()
		c.api.hook = func(w http.ResponseWriter, r *http.Request, resource, name string, cmBody *corev1.ConfigMap) bool {
			if r.Method == http.MethodPut && resource == "configmaps" && name == bridgeTargetConfigMap && cmBody != nil {
				val := cmBody.Data[workerB+".json"]
				if val == `{"target":null}` {
					nullAttempts.Add(1)
					return false // Explicitly allow withdrawal writes to expose any bogus fallback.
				}
				if strings.Contains(val, `"podUid":"pod-02"`) {
					publishConflicts.Add(1)
					writeStatusError(w, apierrors.NewConflict(corev1.Resource("configmaps"), bridgeTargetConfigMap, errors.New("external writer")))
					return true
				}
			}
			return false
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
			t.Fatalf("409 conflict retries ran %d mTLS probes, want exactly 1", probes)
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
		c.api.hook = func(w http.ResponseWriter, r *http.Request, resource, _ string, cmBody *corev1.ConfigMap) bool {
			if r.Method == http.MethodPost && resource == "configmaps" && cmBody != nil && cmBody.Name == bridgeTargetConfigMap {
				if cmBody.Data[workerA+".json"] == `{"target":null}` {
					nullAttempts.Add(1)
					return false
				}
				createConflicts.Add(1)
				writeStatusError(w, apierrors.NewAlreadyExists(corev1.Resource("configmaps"), bridgeTargetConfigMap))
				return true
			}
			return false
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

	t.Run("cancellation during lock wait and 409 conflict backoff exits deterministically without withdrawal", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cs := fake.NewSimpleClientset(&corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: bridgeTargetConfigMap, Namespace: "agents", Labels: targetConfigLabels()},
				Data:       map[string]string{workerB + ".json": wantB},
			})
			fc := &Client{clientset: cs, namespace: "agents"}
			publish := &bridgePublishCheck{
				recheckPod: func(context.Context) (bool, error) { return false, nil },
				checkUID:   func() error { return nil },
			}

			// A. Cancel while durably blocked on lockBridgePublication.
			unlock, _, err := fc.lockBridgePublication(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			var unlockOnce sync.Once
			release := func() { unlockOnce.Do(unlock) }
			defer release()

			lockCtx, cancelLock := context.WithCancel(context.Background())
			lockDone := make(chan error, 1)
			go func() {
				_, err := fc.commitBridgeTargetKey(lockCtx, workerA, wantA, publish)
				lockDone <- err
			}()
			synctest.Wait() // Durably blocked inside lockBridgePublication select.
			cancelLock()
			synctest.Wait()
			if err := <-lockDone; !errors.Is(err, context.Canceled) {
				t.Fatalf("lock-wait cancel err = %v, want context.Canceled", err)
			}
			release()
			cm := bridgeMust(cs.CoreV1().ConfigMaps("agents").Get(context.Background(), bridgeTargetConfigMap, metav1.GetOptions{}))
			if cm.Data[workerA+".json"] != "" || cm.Data[workerB+".json"] != wantB {
				t.Fatalf("lock-wait cancel mutated ConfigMap: %v", cm.Data)
			}

			// B. Cancel while durably blocked inside the 409 conflict backoff timer (strictly before next retry).
			var putAttempts int
			injectConflict := true
			cs.PrependReactor("update", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if !injectConflict {
					return false, nil, nil
				}
				putAttempts++
				return true, nil, apierrors.NewConflict(corev1.Resource("configmaps"), bridgeTargetConfigMap, errors.New("external writer"))
			})
			backoffCtx, cancelBackoff := context.WithCancel(context.Background())
			backoffDone := make(chan error, 1)
			go func() {
				_, err := fc.commitBridgeTargetKey(backoffCtx, workerA, wantA, publish)
				backoffDone <- err
			}()
			synctest.Wait() // Attempt 1 hit 409; goroutine is durably blocked on 15ms backoff timer.
			if putAttempts != 1 {
				t.Fatalf("expected 1 PUT attempt before backoff timer, got %d", putAttempts)
			}
			cancelBackoff()
			synctest.Wait()
			if err := <-backoffDone; !errors.Is(err, context.Canceled) {
				t.Fatalf("backoff cancel err = %v, want context.Canceled", err)
			}
			if putAttempts != 1 {
				t.Fatalf("backoff cancel allowed extra retry: putAttempts=%d, want 1", putAttempts)
			}

			// Verify the SAME Client recovers cleanly after conflict clears with a fresh context.
			injectConflict = false
			if workerInvalid, err := fc.commitBridgeTargetKey(context.Background(), workerA, wantA, publish); err != nil || workerInvalid {
				t.Fatalf("same-Client recovery after backoff cancel: workerInvalid=%v err=%v", workerInvalid, err)
			}
			cm = bridgeMust(cs.CoreV1().ConfigMaps("agents").Get(context.Background(), bridgeTargetConfigMap, metav1.GetOptions{}))
			if cm.Data[workerA+".json"] != wantA || cm.Data[workerB+".json"] != wantB {
				t.Fatalf("same-Client recovery ConfigMap = %v, want A=%s B=%s", cm.Data, wantA, wantB)
			}
		})
	})

	t.Run("combined error priority: unready Pod plus Service 503 still withdraws", func(t *testing.T) {
		pod := bridgeMust(c.cs.CoreV1().Pods("agents").Get(c.ctx, "pod-01", metav1.GetOptions{})).DeepCopy()
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
		bridgeMust(c.cs.CoreV1().Pods("agents").UpdateStatus(c.ctx, pod, metav1.UpdateOptions{}))

		c.api.mu.Lock()
		c.api.hook = func(w http.ResponseWriter, r *http.Request, resource, name string, _ *corev1.ConfigMap) bool {
			if r.Method == http.MethodGet && resource == "services" && name == workerA {
				writeStatusError(w, apierrors.NewServiceUnavailable("transient service read error"))
				return true
			}
			return false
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
		c.api.hook = func(w http.ResponseWriter, r *http.Request, resource, name string, _ *corev1.ConfigMap) bool {
			if r.Method == http.MethodGet && resource == "configmaps" && name == bridgeTargetConfigMap {
				cmGets.Add(1)
			}
			if r.Method == http.MethodPut && resource == "secrets" && name == bridgeSecretName(workerA) {
				writeStatusError(w, apierrors.NewServiceUnavailable("secret store unavailable"))
				return true
			}
			return false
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
		waitStage(t, probeEntered, doneA, "workerA slow probe")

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
		if err := waitDone(t, doneA, "workerA publish after slow probe"); err != nil {
			t.Fatalf("workerA publish: %v", err)
		}
		c.mu.Lock()
		c.dialHook = nil
		c.mu.Unlock()

		// Prove slow confirmBridgePodFresh runs OUTSIDE the global lock and never blocks ClearBridgeTarget.
		recheckEntered := make(chan struct{})
		recheckRelease := make(chan struct{})
		var podLists atomic.Int32
		c.api.mu.Lock()
		c.api.hook = func(_ http.ResponseWriter, r *http.Request, resource, _ string, _ *corev1.ConfigMap) bool {
			if r.Method == http.MethodGet && resource == "pods" && r.URL.Query().Get("labelSelector") == LabelWorker+"="+workerB {
				if podLists.Add(1) == 3 {
					close(recheckEntered)
					<-recheckRelease
				}
			}
			return false
		}
		c.api.mu.Unlock()

		doneB := make(chan error, 1)
		go func() {
			doneB <- c.client.SyncBridgeTarget(c.ctx, c.specs[workerB], c.refs[workerB], c.uidFunc(workerB))
		}()
		waitStage(t, recheckEntered, doneB, "workerB confirmBridgePodFresh")
		clearStart := time.Now()
		if err := c.client.ClearBridgeTarget(c.ctx, workerA); err != nil {
			close(recheckRelease)
			t.Fatalf("ClearBridgeTarget blocked by slow confirmBridgePodFresh: %v", err)
		}
		if time.Since(clearStart) > 300*time.Millisecond {
			close(recheckRelease)
			t.Fatalf("ClearBridgeTarget took %v during slow Pod recheck", time.Since(clearStart))
		}
		close(recheckRelease)
		c.api.mu.Lock()
		c.api.hook = nil
		c.api.mu.Unlock()
		if err := waitDone(t, doneB, "workerB publish after slow recheck"); err != nil {
			t.Fatalf("workerB publish after slow recheck: %v", err)
		}
	})

	t.Run("freshness scenario A: uncontended slow ConfigMap GET rejects replaced K8s Pod even when runtimeUID unchanged", func(t *testing.T) {
		c := newBridgeSyncCluster(t, 1, false)
		workerA := "ctr-000000000001"
		var replaced atomic.Bool
		c.api.mu.Lock()
		c.api.hook = func(_ http.ResponseWriter, r *http.Request, resource, name string, _ *corev1.ConfigMap) bool {
			if r.Method == http.MethodGet && resource == "configmaps" && name == bridgeTargetConfigMap && !replaced.Swap(true) {
				// Replace ONLY the K8s Pod UID during an uncontended ConfigMap GET (keep runtimeUID="pod-01").
				oldPod := bridgeMust(c.cs.CoreV1().Pods("agents").Get(c.ctx, "pod-01", metav1.GetOptions{})).DeepCopy()
				if err := c.cs.CoreV1().Pods("agents").Delete(c.ctx, "pod-01", metav1.DeleteOptions{}); err != nil {
					t.Error(err)
				}
				newPod := oldPod.DeepCopy()
				newPod.Name = "pod-01-replaced"
				newPod.UID = "pod-01-replaced"
				bridgeMust(c.cs.CoreV1().Pods("agents").Create(c.ctx, newPod, metav1.CreateOptions{}))
			}
			return false
		}
		c.api.mu.Unlock()

		err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerA], c.refs[workerA], c.uidFunc(workerA))
		c.api.mu.Lock()
		c.api.hook = nil
		c.api.mu.Unlock()
		if !errors.Is(err, environment.ErrBridgeTargetChanged) {
			t.Fatalf("expected ErrBridgeTargetChanged when K8s Pod replaced during ConfigMap GET, got %v", err)
		}
		if got := c.api.targetData(t)[workerA+".json"]; strings.Contains(got, `"podUid":"pod-01"`) {
			t.Fatalf("stale pod-01 published after K8s Pod replacement during ConfigMap GET: %s", got)
		}
	})

	t.Run("freshness scenario B: K8s Pod replaced during second lock wait is rejected deterministically even when runtimeUID unchanged", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const workerA = "ctr-000000000001"
			refs := environment.ObjectRefs{Namespace: "agents", ContainerID: workerA, Deployment: workerA, Service: workerA}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-01", Namespace: "agents", UID: "pod-01", Labels: bridgeWorkerLabels(refs)},
				Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
			}
			cs := fake.NewSimpleClientset(pod)
			fc := &Client{clientset: cs, namespace: "agents"}
			targetJSON := bridgeTargetJSON(targetForPod("pod-01", workerA+".agents.svc.cluster.local"))

			// Hold lock #1 so attempt 1 durably blocks on lockBridgePublication (waited=true).
			unlock1, _, err := fc.lockBridgePublication(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			var unlock1Once sync.Once
			defer unlock1Once.Do(unlock1)

			var recheckCalls int
			secondRecheck := make(chan struct{})
			secondRecheckRelease := make(chan struct{})
			publish := &bridgePublishCheck{
				recheckPod: func(ctx context.Context) (bool, error) {
					recheckCalls++
					if recheckCalls == 2 {
						close(secondRecheck)
						<-secondRecheckRelease
					}
					return fc.confirmBridgePodFresh(ctx, refs, "pod-01")
				},
				checkUID: func() error { return nil }, // runtimeUID stays "pod-01" throughout!
			}

			done := make(chan error, 1)
			go func() {
				_, err := fc.commitBridgeTargetKey(context.Background(), workerA, targetJSON, publish)
				done <- err
			}()
			synctest.Wait() // Durably parked on lock wait #1 (waited=true, bridgeWriteSeq unchanged!).
			unlock1Once.Do(unlock1)

			<-secondRecheck
			// Acquire lock #2 BEFORE letting the 2nd Pod recheck return, so goroutine durably parks on lock wait #2.
			unlock2, _, err := fc.lockBridgePublication(context.Background())
			if err != nil {
				close(secondRecheckRelease)
				t.Fatal(err)
			}
			var unlock2Once sync.Once
			defer unlock2Once.Do(unlock2)
			close(secondRecheckRelease)

			synctest.Wait() // Durably parked on lock wait #2 (waited=true, bridgeWriteSeq STILL unchanged!).
			// Replace actual K8s Pod UID while parked on lock #2 (runtimeUID remains "pod-01").
			if err := cs.CoreV1().Pods("agents").Delete(context.Background(), "pod-01", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			replaced := pod.DeepCopy()
			replaced.Name, replaced.UID = "pod-01-second-wait", "pod-01-second-wait"
			bridgeMust(cs.CoreV1().Pods("agents").Create(context.Background(), replaced, metav1.CreateOptions{}))
			unlock2Once.Do(unlock2)

			synctest.Wait()
			if err := <-done; !errors.Is(err, environment.ErrBridgeTargetChanged) {
				t.Fatalf("expected ErrBridgeTargetChanged after K8s Pod replacement during 2nd lock wait, got %v", err)
			}
			if recheckCalls != 3 {
				t.Fatalf("expected 3 confirmBridgePodFresh calls across 2 lock waits, got %d", recheckCalls)
			}
			if _, err := cs.CoreV1().ConfigMaps("agents").Get(context.Background(), bridgeTargetConfigMap, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				t.Fatalf("stale target ConfigMap should not have been created after 2nd lock-wait Pod replacement, got err=%v", err)
			}
		})
	})

	t.Run("runtimeUID change during in-flight ConfigMap GET blocks stale write", func(t *testing.T) {
		c := newBridgeSyncCluster(t, 1, false)
		workerA := "ctr-000000000001"
		var mutated atomic.Bool
		c.api.mu.Lock()
		c.api.hook = func(_ http.ResponseWriter, r *http.Request, resource, name string, _ *corev1.ConfigMap) bool {
			if r.Method == http.MethodGet && resource == "configmaps" && name == bridgeTargetConfigMap && !mutated.Swap(true) {
				c.mu.Lock()
				c.runtimeUID[workerA] = "pod-01-replaced"
				c.mu.Unlock()
			}
			return false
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
		cmGets := c.api.cmGets
		podLists := c.api.podLists
		c.api.mu.Unlock()
		t.Logf("12-Worker simultaneous first publish: cm_gets=%d pod_lists=%d creates=%d updates=%d conflicts=%d",
			cmGets, podLists, creates, updates, conflicts)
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
