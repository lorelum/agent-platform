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
	kubescheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
)

// bridgeCASAPIServer wraps a fake.Clientset behind a real HTTP server that
// enforces strict ConfigMap resourceVersion CAS (HTTP 409 Conflict) and
// records all requests and ConfigMap write payloads for anti-false-pass checks.
type bridgeCASAPIServer struct {
	cs     *fake.Clientset
	server *httptest.Server

	mu                    sync.Mutex
	cmVersion             int64
	cmWritePayloads       []map[string]string
	cmConflicts           int
	cmUpdates             int
	cmCreates             int
	getCounts             map[string]int
	hook                  func(r *http.Request, resource, name string, cmBody *corev1.ConfigMap) (int, runtime.Object)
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
		switch r.Method {
		case http.MethodGet:
			if name == "" {
				obj, err = s.cs.AppsV1().Deployments("agents").List(ctx, opts)
			} else {
				obj, err = s.cs.AppsV1().Deployments("agents").Get(ctx, name, metav1.GetOptions{})
			}
		case http.MethodPut:
			var dep appsv1.Deployment
			if _, _, decErr := kubescheme.Codecs.UniversalDeserializer().Decode(rawBody, nil, &dep); decErr != nil {
				err = decErr
			} else {
				obj, err = s.cs.AppsV1().Deployments("agents").Update(ctx, &dep, metav1.UpdateOptions{})
			}
		case http.MethodPost:
			var dep appsv1.Deployment
			if _, _, decErr := kubescheme.Codecs.UniversalDeserializer().Decode(rawBody, nil, &dep); decErr != nil {
				err = decErr
			} else {
				obj, err = s.cs.AppsV1().Deployments("agents").Create(ctx, &dep, metav1.CreateOptions{})
			}
		case http.MethodDelete:
			err = s.cs.AppsV1().Deployments("agents").Delete(ctx, name, metav1.DeleteOptions{})
			obj = &metav1.Status{Status: metav1.StatusSuccess}
		}
	case "replicasets":
		obj, err = s.cs.AppsV1().ReplicaSets("agents").List(ctx, opts)
	case "pods":
		obj, err = s.cs.CoreV1().Pods("agents").List(ctx, opts)
	case "services":
		switch r.Method {
		case http.MethodGet:
			if name == "" {
				obj, err = s.cs.CoreV1().Services("agents").List(ctx, opts)
			} else {
				obj, err = s.cs.CoreV1().Services("agents").Get(ctx, name, metav1.GetOptions{})
			}
		case http.MethodPut:
			var svc corev1.Service
			if _, _, decErr := kubescheme.Codecs.UniversalDeserializer().Decode(rawBody, nil, &svc); decErr != nil {
				err = decErr
			} else {
				obj, err = s.cs.CoreV1().Services("agents").Update(ctx, &svc, metav1.UpdateOptions{})
			}
		case http.MethodDelete:
			err = s.cs.CoreV1().Services("agents").Delete(ctx, name, metav1.DeleteOptions{})
			obj = &metav1.Status{Status: metav1.StatusSuccess}
		}
	case "persistentvolumeclaims":
		switch r.Method {
		case http.MethodGet:
			if name == "" {
				obj, err = s.cs.CoreV1().PersistentVolumeClaims("agents").List(ctx, opts)
			} else {
				obj, err = s.cs.CoreV1().PersistentVolumeClaims("agents").Get(ctx, name, metav1.GetOptions{})
			}
		case http.MethodDelete:
			err = s.cs.CoreV1().PersistentVolumeClaims("agents").Delete(ctx, name, metav1.DeleteOptions{})
			obj = &metav1.Status{Status: metav1.StatusSuccess}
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
			err = s.cs.CoreV1().Secrets("agents").Delete(ctx, name, metav1.DeleteOptions{})
			obj = &metav1.Status{Status: metav1.StatusSuccess}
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
		case http.MethodDelete:
			err = s.cs.CoreV1().ConfigMaps("agents").Delete(ctx, name, metav1.DeleteOptions{})
			obj = &metav1.Status{Status: metav1.StatusSuccess}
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

	mu         sync.Mutex
	dialMap    map[string]string
	runtimeUID map[string]string
	probeHits  map[string]int
	specs      map[string]environment.WorkerSpec
	refs       map[string]environment.ObjectRefs
	passwords  map[string]string
	pods       map[string]*corev1.Pod
	endpoints  map[string]*httptest.Server
	dialHook   func(ctx context.Context, network, address string, next func(context.Context, string, string) (net.Conn, error)) (net.Conn, error)
}

func newBridgeSyncCluster(t *testing.T, workerCount int, publishInitial bool) *bridgeSyncCluster {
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
		pods:       make(map[string]*corev1.Pod),
		endpoints:  make(map[string]*httptest.Server),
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
		c.addReadyWorker(id, fmt.Sprintf("pod-%02d", i+1), catalog, workerBridge, publishInitial)
		t.Cleanup(func() { _ = manager.Unregister(context.Background(), id) })
	}
	return c
}

func (c *bridgeSyncCluster) addReadyWorker(id, uid string, catalog []byte, workerBridge environment.BridgeResolver, publish bool) {
	c.t.Helper()
	spec := testSpec()
	spec.ContainerID, spec.Name = id, id
	spec.SecretRefs[0].SecretName = id + "-paseo-password"
	bridge := bridgeMust(workerBridge(id, environment.ResidentCombination{}))
	spec.Bridge = &bridge
	spec.StorageLayoutVersion = environment.StorageLayoutV2
	combination := environment.ResidentCombination{
		Base:   environment.ResidentImage(spec.Image),
		Agents: map[string]environment.ResidentImage{"codex": environment.ResidentImage(spec.AgentImages["codex"])},
	}
	if err := c.store.SetResidentCandidate(c.ctx, combination); err != nil {
		c.t.Fatal(err)
	}
	if _, _, err := c.store.CreateContainerIdempotent(c.ownerCtx, &usecase.CreateEnvironmentInput{
		Container: environment.Container{
			ID: id, Name: id, Framework: "codex", CatalogSnapshotJSON: string(catalog), ConfigJSON: `{}`,
			ResourcesJSON: `{"requests":{"cpu":"250m","memory":"512Mi"},"limits":{"cpu":"2","memory":"4Gi"}}`,
		},
		ResidentAgents: []string{"codex"},
		CentralEnabled: true,
	}, id, id, 0); err != nil {
		c.t.Fatal(err)
	}
	// Provision directly against the fake clientset for fast setup.
	direct := &Client{clientset: c.cs, namespace: "agents", bridge: c.client.bridge}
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
	c.pods[id] = pod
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
	c.endpoints[id] = srv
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

	t.Run("transient 429 503 and throttle preserve published target without null writes", func(t *testing.T) {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
			c.api.resetStats()
			c.api.mu.Lock()
			c.api.hook = func(r *http.Request, resource, name string, _ *corev1.ConfigMap) (int, runtime.Object) {
				if r.Method == http.MethodGet && resource == "services" && name == workerA {
					if status == http.StatusTooManyRequests {
						return status, statusObj(apierrors.NewTooManyRequests("throttled", 1))
					}
					return status, statusObj(apierrors.NewServiceUnavailable("apiserver busy"))
				}
				return 0, nil
			}
			c.api.mu.Unlock()

			err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerA], c.refs[workerA], c.uidFunc(workerA))
			c.api.mu.Lock()
			c.api.hook = nil
			c.api.mu.Unlock()
			if err == nil {
				t.Fatalf("status %d: expected SyncBridgeTarget error", status)
			}
			if got := c.api.targetData(t)[workerA+".json"]; got != wantA {
				t.Fatalf("status %d withdrew healthy target: got %s, want %s", status, got, wantA)
			}
			c.api.mu.Lock()
			writes := len(c.api.cmWritePayloads)
			c.api.mu.Unlock()
			if writes != 0 {
				t.Fatalf("status %d wrote ConfigMap %d times, want 0", status, writes)
			}
			lease, err := c.admission.Admit(c.ctx, workerA+".example.internal", c.passwords[workerA], false)
			if err != nil || lease.Target.PodUID != "pod-01" {
				t.Fatalf("Admit after status %d: target=%+v err=%v", status, lease.Target, err)
			}
		}
	})

	t.Run("409 conflict exhaustion on real publish Update does not fall back to null write", func(t *testing.T) {
		// Clear workerB entry first so SyncBridgeTarget MUST perform a real publish Update.
		cm := bridgeMust(c.cs.CoreV1().ConfigMaps("agents").Get(c.ctx, bridgeTargetConfigMap, metav1.GetOptions{})).DeepCopy()
		delete(cm.Data, workerB+".json")
		c.api.mu.Lock()
		c.api.cmVersion++
		cm.ResourceVersion = strconv.FormatInt(c.api.cmVersion, 10)
		c.api.mu.Unlock()
		bridgeMust(c.cs.CoreV1().ConfigMaps("agents").Update(c.ctx, cm, metav1.UpdateOptions{}))

		c.api.resetStats()
		var publishConflicts, nullAttempts atomic.Int32
		c.api.mu.Lock()
		c.api.hook = func(r *http.Request, resource, name string, cmBody *corev1.ConfigMap) (int, runtime.Object) {
			if r.Method == http.MethodPut && resource == "configmaps" && name == bridgeTargetConfigMap && cmBody != nil {
				val := cmBody.Data[workerB+".json"]
				if val == `{"target":null}` {
					nullAttempts.Add(1)
					return 0, nil // Explicitly allow withdrawal writes so any bogus fallback would be exposed.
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
		data := c.api.targetData(t)
		if data[workerA+".json"] != wantA {
			t.Fatalf("workerA entry corrupted during workerB 409 exhaustion: %s", data[workerA+".json"])
		}
		if _, exists := data[workerB+".json"]; exists {
			t.Fatalf("workerB entry unexpectedly written: %s", data[workerB+".json"])
		}
		// Restore workerB cleanly once contention clears.
		if err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerB], c.refs[workerB], c.uidFunc(workerB)); err != nil {
			t.Fatalf("republish workerB: %v", err)
		}
		if got := c.api.targetData(t)[workerB+".json"]; got != wantB {
			t.Fatalf("workerB target after recovery = %s, want %s", got, wantB)
		}
	})

	t.Run("cancellation during lock wait and conflict backoff exits promptly without withdrawal", func(t *testing.T) {
		unlock, err := c.client.lockBridgePublication(c.ctx)
		if err != nil {
			t.Fatal(err)
		}
		probeDone := make(chan struct{}, 1)
		c.mu.Lock()
		c.dialHook = func(dctx context.Context, network, address string, next func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
			conn, err := next(dctx, network, address)
			select {
			case probeDone <- struct{}{}:
			default:
			}
			return conn, err
		}
		c.mu.Unlock()
		c.api.resetStats()

		cancelCtx, cancel := context.WithCancel(c.ctx)
		done := make(chan error, 1)
		go func() {
			done <- c.client.SyncBridgeTarget(cancelCtx, c.specs[workerA], c.refs[workerA], c.uidFunc(workerA))
		}()
		<-probeDone
		time.Sleep(40 * time.Millisecond)
		cancelStart := time.Now()
		cancel()
		err = <-done
		elapsed := time.Since(cancelStart)
		unlock()
		c.mu.Lock()
		c.dialHook = nil
		c.mu.Unlock()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from lock wait, got %v", err)
		}
		if elapsed > 300*time.Millisecond {
			t.Fatalf("lock wait did not exit promptly on cancel: %v", elapsed)
		}
		c.api.mu.Lock()
		writes := len(c.api.cmWritePayloads)
		c.api.mu.Unlock()
		if writes != 0 {
			t.Fatalf("canceled sync wrote ConfigMap %d times, want 0", writes)
		}
		if got := c.api.targetData(t)[workerA+".json"]; got != wantA {
			t.Fatalf("canceled sync withdrew workerA: %s", got)
		}
		// Another Worker publishes normally right after, and fresh ctx Admit succeeds.
		if err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerB], c.refs[workerB], c.uidFunc(workerB)); err != nil {
			t.Fatalf("workerB sync after workerA cancel: %v", err)
		}
		if _, err := c.admission.Admit(c.ctx, workerA+".example.internal", c.passwords[workerA], false); err != nil {
			t.Fatalf("Admit workerA with fresh ctx: %v", err)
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

		// Restore Ready and republish for subsequent subtests.
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		bridgeMust(c.cs.CoreV1().Pods("agents").UpdateStatus(c.ctx, pod, metav1.UpdateOptions{}))
		if err := c.client.SyncBridgeTarget(c.ctx, c.specs[workerA], c.refs[workerA], c.uidFunc(workerA)); err != nil {
			t.Fatalf("republish workerA: %v", err)
		}
	})

	t.Run("leaf mismatch early withdrawal stays withdrawn even if Secret write hits 503", func(t *testing.T) {
		pod := bridgeMust(c.cs.CoreV1().Pods("agents").Get(c.ctx, "pod-01", metav1.GetOptions{})).DeepCopy()
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
		bridgeMust(c.cs.CoreV1().Pods("agents").UpdateStatus(c.ctx, pod, metav1.UpdateOptions{}))
		sec := bridgeMust(c.cs.CoreV1().Secrets("agents").Get(c.ctx, bridgeSecretName(workerA), metav1.GetOptions{})).DeepCopy()
		sec.Annotations[bridgePodUIDKey] = "pod-stale-uid"
		bridgeMust(c.cs.CoreV1().Secrets("agents").Update(c.ctx, sec, metav1.UpdateOptions{}))

		c.api.mu.Lock()
		c.api.hook = func(r *http.Request, resource, name string, _ *corev1.ConfigMap) (int, runtime.Object) {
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
	})

	t.Run("definitive TLS mismatch withdraws and reports tls_probe / target_unavailable", func(t *testing.T) {
		// Point workerB's bridge dial to workerA's TLS server (mismatched leaf identity).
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
	t.Run("slow probe does not block other Worker writes and stale Pod UID is rejected before write", func(t *testing.T) {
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

		// Freshness check: pass probe outside lock, then change runtime UID while waiting for write lock.
		c.mu.Lock()
		c.dialHook = nil
		c.mu.Unlock()
		unlock, err := c.client.lockBridgePublication(c.ctx)
		if err != nil {
			t.Fatal(err)
		}
		probeDone := make(chan struct{}, 1)
		c.mu.Lock()
		c.dialHook = func(dctx context.Context, network, address string, next func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
			conn, err := next(dctx, network, address)
			select {
			case probeDone <- struct{}{}:
			default:
			}
			return conn, err
		}
		c.mu.Unlock()

		// Clear workerB so it must acquire lock to write.
		staleDone := make(chan error, 1)
		go func() {
			staleDone <- c.client.SyncBridgeTarget(c.ctx, c.specs[workerB], c.refs[workerB], c.uidFunc(workerB))
		}()
		<-probeDone
		// Give workerB a moment to pass verify() and park on the write lock, then mutate Pod UID.
		time.Sleep(40 * time.Millisecond)
		c.mu.Lock()
		c.runtimeUID[workerB] = "pod-02-replaced"
		c.mu.Unlock()
		unlock()

		if err := <-staleDone; err == nil {
			t.Fatal("expected stale UID rejection before ConfigMap write")
		}
		if got := c.api.targetData(t)[workerB+".json"]; got != `{"target":null}` {
			t.Fatalf("stale target was published after UID change while waiting for lock: %s", got)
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

			// Verify drift repair still works when ConfigMap or Service drifts.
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

func TestBridgeTrafficIsolationAndCapacity(t *testing.T) {
	t.Run("foreground admission succeeds when both lifecycle and background bridge budgets are exhausted", func(t *testing.T) {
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

		// Confirm lifecycle ReadPaseoPassword stays on lifecycle bucket (fails fast under congestedLifecycle).
		lifeCtx, lifeCancel := context.WithTimeout(c.ctx, 200*time.Millisecond)
		defer lifeCancel()
		if _, err := c.client.ReadPaseoPassword(lifeCtx, workerA); err == nil {
			t.Fatal("expected lifecycle ReadPaseoPassword to use congested lifecycle bucket, not admission bucket")
		}

		// Confirm Custom history ReadPaseoHistoryPasswordGeneration stays on background bucket.
		histCtx, histCancel := context.WithTimeout(c.ctx, 200*time.Millisecond)
		defer histCancel()
		if _, _, err := c.client.ReadPaseoHistoryPasswordGeneration(histCtx, workerA); err == nil {
			t.Fatal("expected history password check to use congested background bucket, not admission bucket")
		}
	})

	t.Run("30 Running Workers plus 10 sustained active Custom history loops and continuous cold admissions", func(t *testing.T) {
		const workerCount = 30
		const longPollSessions = 10
		c := newBridgeSyncCluster(t, workerCount, true)
		c.api.resetStats()

		runCtx, stop := context.WithCancel(c.ctx)
		defer stop()

		var historyReads, historyErrs, admitOK, admitErrs atomic.Int64
		var maxAdmitNs atomic.Int64
		var bgWG sync.WaitGroup

		// 10 sustained active Custom long-poll history loops (4s period, 6 K8s reads per cycle: pre-park + wakeup -> ~15 QPS).
		for i := 0; i < longPollSessions; i++ {
			id := fmt.Sprintf("ctr-%012x", i+1)
			podUID := fmt.Sprintf("pod-%02d", i+1)
			stored := environment.K8sRefs{Complete: true, Deployment: id, Service: id}
			bgWG.Go(func() {
				runCheck := func() bool {
					for range 2 {
						reqCtx, cancel := context.WithTimeout(runCtx, 4*time.Second)
						_, _, pwErr := c.client.ReadPaseoHistoryPasswordGeneration(reqCtx, id)
						histErr := c.client.VerifyPaseoHistoryTarget(reqCtx, id, stored, podUID)
						cancel()
						if runCtx.Err() != nil {
							return false
						}
						if pwErr != nil || histErr != nil {
							historyErrs.Add(1)
						} else {
							historyReads.Add(1)
						}
					}
					return true
				}
				// Stagger start across the first second to mimic live active tabs, then repeat every 4s.
				select {
				case <-runCtx.Done():
					return
				case <-time.After(time.Duration(i) * 80 * time.Millisecond):
				}
				if !runCheck() {
					return
				}
				ticker := time.NewTicker(4 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-runCtx.Done():
						return
					case <-ticker.C:
						if !runCheck() {
							return
						}
					}
				}
			})
		}

		// Continuous cross-Worker cold admissions across all 30 Workers.
		bgWG.Go(func() {
			for i := 0; runCtx.Err() == nil; i++ {
				id := fmt.Sprintf("ctr-%012x", (i%workerCount)+1)
				start := time.Now()
				reqCtx, cancel := context.WithTimeout(runCtx, 8*time.Second)
				lease, err := c.admission.Admit(reqCtx, id+".example.internal", c.passwords[id], false)
				cancel()
				if runCtx.Err() != nil {
					return
				}
				elapsed := time.Since(start).Nanoseconds()
				for {
					prev := maxAdmitNs.Load()
					if elapsed <= prev || maxAdmitNs.CompareAndSwap(prev, elapsed) {
						break
					}
				}
				if err != nil || lease.Target.PodUID != fmt.Sprintf("pod-%02d", (i%workerCount)+1) {
					admitErrs.Add(1)
				} else {
					admitOK.Add(1)
				}
			}
		})

		cycleStart := time.Now()
		if err := c.reconciler.ReconcileOnce(c.ctx); err != nil {
			stop()
			bgWG.Wait()
			t.Fatalf("30-Worker ReconcileOnce: %v", err)
		}
		cycleElapsed := time.Since(cycleStart)
		stop()
		bgWG.Wait()

		c.api.mu.Lock()
		conflicts := c.api.cmConflicts
		writes := len(c.api.cmWritePayloads)
		c.api.mu.Unlock()
		t.Logf("30 Workers + 10 history loops: cycle=%v admissions_ok=%d admissions_err=%d max_admit=%v history_ok=%d history_err=%d cm_writes=%d cm_conflicts=%d",
			cycleElapsed, admitOK.Load(), admitErrs.Load(), time.Duration(maxAdmitNs.Load()), historyReads.Load(), historyErrs.Load(), writes, conflicts)

		if cycleElapsed >= environment.DefaultReconcileInterval {
			t.Fatalf("30-Worker reconcile cycle exceeded 60s interval: %v", cycleElapsed)
		}
		if writes != 0 || conflicts != 0 {
			t.Fatalf("steady-state 30-Worker cycle wrote/conflicted ConfigMap: writes=%d conflicts=%d", writes, conflicts)
		}
		if admitErrs.Load() != 0 || admitOK.Load() == 0 {
			t.Fatalf("cold admissions during 30-Worker load: ok=%d err=%d", admitOK.Load(), admitErrs.Load())
		}
		if historyErrs.Load() != 0 || historyReads.Load() == 0 {
			t.Fatalf("Custom history loops during 30-Worker load: ok=%d err=%d", historyReads.Load(), historyErrs.Load())
		}
		if time.Duration(maxAdmitNs.Load()) >= 8*time.Second {
			t.Fatalf("max cold admission latency exceeded 8s budget: %v", time.Duration(maxAdmitNs.Load()))
		}
		data := c.api.targetData(t)
		for i := 0; i < workerCount; i++ {
			id := fmt.Sprintf("ctr-%012x", i+1)
			want := bridgeTargetJSON(targetForPod(fmt.Sprintf("pod-%02d", i+1), id+".agents.svc.cluster.local"))
			if data[id+".json"] != want {
				t.Fatalf("worker %s target lost under 30-Worker load: got %s", id, data[id+".json"])
			}
		}
	})
}
