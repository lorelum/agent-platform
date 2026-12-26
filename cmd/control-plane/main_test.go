package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	httpsrv "github.com/lorelum/agent-platform/internal/controlplane/adapters/httpapi"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite/sqlitetest"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane/config"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/native/codex"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
)

// replicaOperator 是只经 WorkerOperator 窄接口的内存替身（issue #81：cmd 包
// 不得 import k8s.io/*，client-go fake 只在 adapters/kubernetes 使用）。断言对象是
// lifecycle 编排本身——后台对哪些副本期望发起收敛、是否把 running worker
// 缩到 0；真实 REST 语义由 adapters/kubernetes 的 client 测试覆盖。未实现的
// WorkerOperator 操作保持 panic（测试路径不触碰）。
type replicaOperator struct {
	environment.WorkerOperator

	mu        sync.Mutex
	replicas  map[string]int32 // deployment 名 -> 当前副本（伪对象态）
	reads     int              // Reconcile 实际对拍次数（证明多轮真实执行）
	zeroed    int              // 任何路径把副本写成 0 的次数（自动回收哨兵）
	cycleDone chan struct{}    // ListManaged 完成一轮 reconcile 的信号
}

func (o *replicaOperator) Reconcile(_ context.Context, spec environment.WorkerSpec) (environment.ReconcileResult, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	current, ok := o.replicas[spec.ContainerID]
	if !ok {
		return environment.ReconcileResult{}, fmt.Errorf("deployment %q not found", spec.ContainerID)
	}
	o.reads++
	want := int32(1)
	if spec.Replicas != nil {
		want = *spec.Replicas
	}
	if want == current {
		return environment.ReconcileResult{}, nil
	}
	o.replicas[spec.ContainerID] = want
	if want == 0 {
		o.zeroed++
	}
	return environment.ReconcileResult{Changed: true}, nil
}

func (o *replicaOperator) Scale(_ context.Context, refs environment.ObjectRefs, to int32) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, ok := o.replicas[refs.Deployment]; !ok {
		return fmt.Errorf("deployment %q not found", refs.Deployment)
	}
	o.replicas[refs.Deployment] = to
	if to == 0 {
		o.zeroed++
	}
	return nil
}

func (o *replicaOperator) ListManaged(_ context.Context) ([]environment.ObjectRefs, error) {
	o.mu.Lock()
	refs := make([]environment.ObjectRefs, 0, len(o.replicas))
	for name := range o.replicas {
		refs = append(refs, environment.ObjectRefs{Namespace: "agents", ContainerID: name, Deployment: name})
	}
	o.mu.Unlock()
	// cycleDone 在持锁外发送：ReconcileOnce 的 wg.Wait() 已保证本轮所有
	// Reconcile 完成，收到信号即一轮完整对拍（含内存态可见性）。
	o.cycleDone <- struct{}{}
	return refs, nil
}

// state 快照伪对象态与计数（cycleDone 之后调用，goroutine 已同步）。
func (o *replicaOperator) state() (replicas int32, reads, zeroed int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.replicas["worker-id"], o.reads, o.zeroed
}

func TestProductionBackgroundNeverAutomaticallyReleasesEnvironment(t *testing.T) {
	ctx := context.Background()
	store, _ := sqlitetest.New(t)
	accountService, err := accounts.NewWithMinCostForTest(store)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := accountService.Initialize(ctx, "operator", rand.Text())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := json.Marshal(codex.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterEnvironment(ctx, &environment.Container{ID: "worker-id", Name: "display-name", Framework: "codex", Status: "running", OwnerUserID: owner.ID, CatalogSnapshotJSON: string(snapshot)}); err != nil {
		t.Fatal(err)
	}
	// Reconcile a resident with an explicitly selected combination.
	combination := environment.ResidentCombination{Base: environment.ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: "baseline-v3.0"}, Agents: map[string]environment.ResidentImage{"codex": {Repository: "ghcr.io/example/codex-assets", Tag: "baseline-v3.0"}}}
	if err := store.SetK8sRefs(ctx, "worker-id", environment.K8sRefs{Deployment: "worker-id", Service: "worker-id", ConfigMap: "worker-id-config", VolumeClaims: map[string]string{"workspace": "project", "codex-home": "codex-data", "paseo-home": "paseo-data"}, IdentitySecret: "worker-id-paseo-identity", Combination: &combination, Complete: true}); err != nil {
		t.Fatal(err)
	}
	operator := &replicaOperator{replicas: map[string]int32{"worker-id": 1}, cycleDone: make(chan struct{}, 1)}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	lifecycle := environment.NewService(store, operator, nil, nil, "agents", logger)
	configApp := agentconfig.NewApplication(store, nil, lifecycle, nil, nil)
	creator := usecase.NewCreator(usecase.CreatorDeps{
		Store:         store,
		Environment:   lifecycle,
		AgentConfig:   configApp,
		MaxContainers: 10,
	})
	_ = creator // Installs the same projection and post-ready coordination as main.
	// Run exactly the production background entry and observe completed cycles.
	runCycle := func() {
		t.Helper()
		cycleCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); runLifecycleBackground(cycleCtx, lifecycle, logger) }()
		select {
		case <-operator.cycleDone:
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatal("production reconcile did not execute")
		}
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("background did not stop")
		}
	}
	for range 3 {
		runCycle()
	}
	c, err := store.GetContainer(ctx, "worker-id")
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != "running" {
		t.Fatalf("background released running worker: %+v", c)
	}
	replicas, reads, zeroed := operator.state()
	if replicas != 1 {
		t.Fatalf("running replica drift: %d", replicas)
	}
	if zeroed != 0 {
		t.Fatal("automatic background requested Scale 0")
	}
	if reads < 3 {
		t.Fatalf("expected repeated reconcile reads, got %d", reads)
	}
	// Positive control: explicitly released desired state must still repair 1=>0.
	if ok, err := store.ConditionalRelease(ctx, "worker-id"); err != nil || !ok {
		t.Fatalf("manual desired release: %v %v", ok, err)
	}
	runCycle()
	replicas, _, zeroed = operator.state()
	if replicas != 0 {
		t.Fatal("released replica drift was not repaired")
	}
	if zeroed != 1 {
		t.Fatalf("positive control must zero exactly once, got %d", zeroed)
	}
}

func TestAssembleControlPlaneOptionalModes(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("local HTTP/DB mode without K8s, Admission, or Execution", func(t *testing.T) {
		store, _ := sqlitetest.New(t)
		accountService, err := accounts.NewWithMinCostForTest(store)
		if err != nil {
			t.Fatal(err)
		}
		owner, err := accountService.Initialize(ctx, "operator", rand.Text())
		if err != nil {
			t.Fatal(err)
		}
		if err := store.RegisterEnvironment(ctx, &environment.Container{
			ID: "ctr-local", Name: "local-worker", Framework: "codex", Status: "running", OwnerUserID: owner.ID,
		}); err != nil {
			t.Fatal(err)
		}

		cfg := &config.Config{
			APIToken:        "admin-token",
			GatewayAdminURL: "http://127.0.0.1:18080",
			K8sConfigured:   false,
		}
		app, err := assembleControlPlane(ctx, cfg, store, logger)
		if err != nil {
			t.Fatalf("assemble local mode: %v", err)
		}
		defer app.cleanup()
		if app.k8sClient != nil {
			t.Fatal("local mode unexpectedly initialized K8s client")
		}
		if app.execSvc != nil {
			t.Fatal("disabled Execution unexpectedly initialized execution service")
		}

		req := func(method, path, body string) *httptest.ResponseRecorder {
			t.Helper()
			r := httptest.NewRequest(method, path, strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer admin-token")
			if body != "" {
				r.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			app.server.Handler().ServeHTTP(rec, r)
			return rec
		}

		for _, path := range []string{
			"/healthz", "/readyz",
			"/v1/public-resources", "/v1/omp-configs", "/v1/github-configs",
			"/v1/lark-configs", "/v1/mcp-sources", "/v1/plugin-sources?agent=omp",
			"/v1/agent-runs", "/v1/users",
		} {
			if rec := req(http.MethodGet, path, ""); rec.Code != http.StatusOK {
				t.Fatalf("GET %s = %d %s, want 200", path, rec.Code, rec.Body.String())
			}
		}

		// Without ipcManager, container responses omit runtime snapshots.
		if rec := req(http.MethodGet, "/v1/containers", ""); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"runtime"`) {
			t.Fatalf("GET /v1/containers = %d %s", rec.Code, rec.Body.String())
		}

		// Without K8s, worker creation and container logs keep unavailable 503 semantics.
		if rec := req(http.MethodPost, "/v1/containers", `{"name":"w","agents":["codex"]}`); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("POST /v1/containers without K8s = %d %s, want 503", rec.Code, rec.Body.String())
		}
		if rec := req(http.MethodGet, "/v1/containers/ctr-local/logs", ""); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("GET /v1/containers/ctr-local/logs without K8s = %d %s, want 503", rec.Code, rec.Body.String())
		}

		// Without AdmissionNamespace, environment admission remains disabled (503).
		if rec := req(http.MethodPut, "/v1/environments/task", `{"image":"ghcr.io/allowed/img:v1"}`); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "ENVIRONMENT_ADMISSION_UNAVAILABLE") {
			t.Fatalf("PUT /v1/environments/task without Admission = %d %s", rec.Code, rec.Body.String())
		}

		// Without ExecutionToken, execution endpoint rejects without starting execution service.
		if rec := req(http.MethodPost, "/v1/executions", ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("POST /v1/executions without Execution = %d %s, want 401", rec.Code, rec.Body.String())
		}
		// Without SandboxEnabled, Sandbox endpoints return uniform 503 SANDBOX_UNAVAILABLE.
		if rec := req(http.MethodGet, "/v1/sandbox/capabilities", ""); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "SANDBOX_UNAVAILABLE") {
			t.Fatalf("GET /v1/sandbox/capabilities without Sandbox = %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("Admission enabled while Execution remains disabled", func(t *testing.T) {
		store, _ := sqlitetest.New(t)
		accountService, err := accounts.NewWithMinCostForTest(store)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := accountService.Initialize(ctx, "operator", rand.Text()); err != nil {
			t.Fatal(err)
		}

		cfg := &config.Config{
			APIToken:              "admin-token",
			GatewayAdminURL:       "http://127.0.0.1:18080",
			AdmissionNamespace:    "agent-admission",
			EnvironmentRegistries: []string{"ghcr.io/allowed/"},
		}
		app, err := assembleControlPlane(ctx, cfg, store, logger)
		if err != nil {
			t.Fatalf("assemble admission mode: %v", err)
		}
		defer app.cleanup()
		if app.execSvc != nil {
			t.Fatal("disabled Execution unexpectedly initialized execution service")
		}

		// With admin initialized, invalid JSON passes requireAuth and enters the wired
		// environment admission handler (400), rather than failing auth or returning 503.
		r := httptest.NewRequest(http.MethodPut, "/v1/environments/task", strings.NewReader(`{invalid`))
		r.Header.Set("Authorization", "Bearer admin-token")
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		app.server.Handler().ServeHTTP(rec, r)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("PUT /v1/environments/task with Admission = %d %s, want 400", rec.Code, rec.Body.String())
		}
	})

	t.Run("Pure Sandbox assembly without gateway, admission, or ExecutionToken", func(t *testing.T) {
		// Generate runtime Sandbox Server CA, Client CA, and CP Client leaf Secrets.
		now := time.Now().UTC()
		genCA := func(serial int64) (*x509.Certificate, *ecdsa.PrivateKey, []byte, []byte) {
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			tmpl := &x509.Certificate{
				SerialNumber: big.NewInt(serial), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(72 * time.Hour),
				IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
			}
			der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
			if err != nil {
				t.Fatal(err)
			}
			cert, _ := x509.ParseCertificate(der)
			privDER, _ := x509.MarshalPKCS8PrivateKey(key)
			return cert, key,
				pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
				pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER})
		}
		_, _, sCAPEM, sKeyPEM := genCA(11)
		cCA, cKey, cCAPEM, _ := genCA(12)
		leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		u, _ := url.Parse(daemonv1.CPClientSPIFFE)
		leafTmpl := &x509.Certificate{
			SerialNumber: big.NewInt(13), NotBefore: now.Add(-time.Minute), NotAfter: now.Add(48 * time.Hour),
			BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, URIs: []*url.URL{u},
		}
		leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, cCA, leafKey.Public(), cKey)
		if err != nil {
			t.Fatal(err)
		}
		leafPrivDER, _ := x509.MarshalPKCS8PrivateKey(leafKey)
		cpLeafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
		cpLeafKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: leafPrivDER})

		// Local isolated httptest K8s apiserver serving ONLY the two CP Sandbox TLS Secrets.
		k8sSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/namespaces/agent-platform/secrets/sandbox-server-ca":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"apiVersion": "v1", "kind": "Secret",
					"metadata": map[string]any{"name": "sandbox-server-ca", "namespace": "agent-platform"},
					"data": map[string]string{
						"tls.crt": base64.StdEncoding.EncodeToString(sCAPEM),
						"tls.key": base64.StdEncoding.EncodeToString(sKeyPEM),
					},
				})
			case "/api/v1/namespaces/agent-platform/secrets/sandbox-cp-client":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"apiVersion": "v1", "kind": "Secret",
					"metadata": map[string]any{"name": "sandbox-cp-client", "namespace": "agent-platform"},
					"data": map[string]string{
						"ca.crt":  base64.StdEncoding.EncodeToString(cCAPEM),
						"tls.crt": base64.StdEncoding.EncodeToString(cpLeafPEM),
						"tls.key": base64.StdEncoding.EncodeToString(cpLeafKeyPEM),
					},
				})
			default:
				http.Error(w, `{"kind":"Status","status":"Failure","reason":"NotFound","code":404}`, http.StatusNotFound)
			}
		}))
		defer k8sSrv.Close()

		caPath := filepath.Join(t.TempDir(), "k8s-ca.pem")
		if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: k8sSrv.Certificate().Raw}), 0o600); err != nil {
			t.Fatal(err)
		}

		var rawTok [24]byte
		_, _ = rand.Read(rawTok[:])
		callerTok := "sbx_" + hex.EncodeToString(rawTok[:])

		store, _ := sqlitetest.New(t)
		cfg := &config.Config{
			// Unreachable gateway + empty GatewayAdminToken + no ExecutionToken + no AdmissionNamespace!
			GatewayAdminURL:        "http://127.0.0.1:1",
			K8sAPIURL:              k8sSrv.URL,
			K8sToken:               "fake-k8s-sa-token",
			K8sCAFile:              caPath,
			K8sNamespace:           "agent-platform",
			K8sConfigured:          true,
			SandboxEnabled:         true,
			SandboxServerCASecret:  config.DefaultSandboxServerCASecret,
			SandboxClientSecret:    config.DefaultSandboxClientSecret,
			SandboxGlobalMaxActive: 4,
			SandboxGlobalMaxQueued: 8,
			SandboxCallers: []config.SandboxCaller{
				{CallerPolicy: sandbox.CallerPolicy{CallerID: "caller-cold", MaxActive: 2, MaxQueued: 4}, Tokens: []string{callerTok}},
			},
			SandboxTemplates: []sandbox.TemplateSpec{{
				Name:              "ubuntu-node-offline",
				Platform:          sandbox.PlatformLinuxAMD64,
				ImageDigest:       "registry.example.internal/sandbox/ubuntu@sha256:1111111111111111111111111111111111111111111111111111111111111111",
				DaemonImageDigest: "registry.example.internal/ap/daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222",
				UID:               1000,
				GID:               1000,
				DefaultWorkdir:    "/work/workspace",
				DefaultNetwork:    sandbox.NetworkNone,
				ResourceProfile:   sandbox.ResourceProfileStandard,
			}},
		}

		k8sClient, err := k8s.NewClient(cfg.K8sAPIURL, k8s.ClientAuth{BearerToken: cfg.K8sToken}, cfg.K8sCAFile, cfg.K8sNamespace)
		if err != nil {
			t.Fatalf("k8s.NewClient: %v", err)
		}

		// Seed a leftover starting upload from a simulated prior CP crash and verify
		// assembleSandboxService atomically promotes it to unknown + write_fenced=true
		// BEFORE any HTTP routes are constructed or exposed.
		seedNow := time.Now().UTC().Truncate(time.Second)
		seedID := "11111111-1111-4111-8111-111111111111"
		seedReq := sandbox.CreateRequest{Template: "ubuntu-node-offline"}
		seedDefaults := sandbox.RequestDefaults{
			ResourceProfile: sandbox.ResourceProfileStandard, Network: sandbox.NetworkNone,
			QueueTimeoutSeconds: 300, ProvisioningTimeoutSeconds: 120, IdleTimeoutSeconds: 300, TTLSeconds: 1800,
		}
		seedCreateFP, _ := sandbox.ComputeCreateFingerprint(seedReq, seedDefaults)
		if _, _, err := store.AcceptSandbox(ctx, sandbox.AcceptParams{
			CallerID: "caller-a", CreateKey: "ck-crash-recovery", Request: seedReq,
			PrepareNew: func(_, _ int) (sandbox.Sandbox, error) {
				return sandbox.Sandbox{
					ID: seedID, CallerID: "caller-a", CreateKey: "ck-crash-recovery",
					RequestFingerprint: seedCreateFP, CreationID: "cid-crash",
					RequestDefaults: seedDefaults, TemplateName: "ubuntu-node-offline",
					Network: sandbox.NetworkNone, ResourceProfile: sandbox.ResourceProfileStandard,
					TemplateSnapshot:    sandbox.TemplateSnapshot{Name: "ubuntu-node-offline", Platform: sandbox.PlatformLinuxAMD64, ImageDigest: "img", DaemonImageDigest: "dimg", UID: 1000, GID: 1000, DefaultWorkdir: "/work/workspace", CPUMillis: 2000, MemoryMiB: 4096, EphemeralStorageMiB: 4096, WorkVolumeMiB: 4096},
					QueueTimeoutSeconds: 300, ProvisioningTimeoutSeconds: 120, IdleTimeoutSeconds: 300, TTLSeconds: 1800,
					State: sandbox.StateQueued, CreatedAt: sandbox.FormatTimestamp(seedNow),
					QueueDeadlineAt: sandbox.FormatTimestamp(seedNow.Add(5 * time.Minute)),
					SecretName:      "sbx-" + seedID + "-tls", SecretOp: sandbox.OpNeverStarted,
					PodName: "sbx-" + seedID, PodOp: sandbox.OpNeverStarted, UpdatedAt: sandbox.FormatTimestamp(seedNow),
				}, nil
			},
		}); err != nil {
			t.Fatalf("seed sandbox: %v", err)
		}
		_, _ = store.ClaimNextQueuedSandbox(ctx, seedNow, 4, func(string, string) sandbox.DequeueDecision {
			return sandbox.DequeueDecision{Authorized: true, MaxActive: 2}
		})
		_ = store.RecordSecretOutcome(ctx, seedID, sandbox.OpSucceeded, "sec-crash", false, seedNow)
		_ = store.RecordPodOutcome(ctx, seedID, sandbox.OpSucceeded, "pod-crash", false, seedNow)
		_, _ = store.MarkSandboxReady(ctx, seedID, "pod-crash", 3600, seedNow)
		seedSHA := strings.Repeat("a", 64)
		seedUpFP, _ := sandbox.ComputeUploadFingerprint(seedSHA, daemonv1.UploadModeFile, "/work/workspace/a.txt")
		if _, err := store.BeginSandboxUpload(ctx, sandbox.BeginUploadParams{
			CallerID: "caller-a", SandboxID: seedID, UploadKey: "up-leftover-crash", AttemptID: "att-crash-1",
			RequestFingerprint: seedUpFP, Mode: daemonv1.UploadModeFile, Target: "/work/workspace/a.txt",
			ContentSHA256: seedSHA, UploadTimeout: 2 * time.Minute, Now: seedNow,
		}); err != nil {
			t.Fatalf("seed starting upload: %v", err)
		}

		sandboxSvc, err := assembleSandboxService(ctx, cfg, store, k8sClient, nil, logger)
		if err != nil {
			t.Fatalf("assembleSandboxService failed: %v", err)
		}
		if sandboxSvc == nil {
			t.Fatal("expected non-nil sandboxSvc")
		}
		recoveredUp, err := sandboxSvc.GetUploadByKey(ctx, "caller-a", seedID, "up-leftover-crash")
		if err != nil || recoveredUp.Status != sandbox.UploadStatusUnknown {
			t.Fatalf("expected startup recovery to promote starting->unknown before routes open, got %+v err=%v", recoveredUp, err)
		}
		recoveredSB, err := sandboxSvc.Get(ctx, "caller-a", seedID)
		if err != nil || !recoveredSB.WriteFenced {
			t.Fatalf("expected startup recovery to set writeFenced=true, got %+v err=%v", recoveredSB, err)
		}
		srv := httpsrv.NewServer(httpsrv.ServerDeps{
			Config:    cfg,
			Logger:    logger,
			Sandboxes: sandboxSvc,
		})

		do := func(method, path, key, body string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, path, strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer "+callerTok)
			if key != "" {
				r.Header.Set("Idempotency-Key", key)
			}
			if body != "" {
				r.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, r)
			return rec
		}

		// Capabilities & templates work offline with zero gateway / zero Registry.
		if rec := do(http.MethodGet, "/v1/sandbox/capabilities", "", ""); rec.Code != http.StatusOK {
			t.Fatalf("capabilities: %d %s", rec.Code, rec.Body.String())
		}
		// Model and internet capabilities explicitly rejected (422), never downgraded to none.
		if rec := do(http.MethodPost, "/v1/sandboxes", "k-model", `{"template":"ubuntu-node-offline","network":"gateway-only"}`); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "SANDBOX_MODEL_CAPABILITY_DISABLED") {
			t.Fatalf("gateway-only in Slice A: %d %s", rec.Code, rec.Body.String())
		}
		if rec := do(http.MethodPost, "/v1/sandboxes", "k-internet", `{"template":"ubuntu-node-offline","network":"internet"}`); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "SANDBOX_INTERNET_CAPABILITY_DISABLED") {
			t.Fatalf("internet while disabled: %d %s", rec.Code, rec.Body.String())
		}
		// Create sandbox, discard response, recover exact ID via GET /v1/sandbox/create-keys/{key}, then cancel queued!
		cRec := do(http.MethodPost, "/v1/sandboxes", "k-cold-1", `{"template":"ubuntu-node-offline"}`)
		if cRec.Code != http.StatusAccepted {
			t.Fatalf("create: %d %s", cRec.Code, cRec.Body.String())
		}
		var created sandbox.SandboxView
		_ = json.Unmarshal(cRec.Body.Bytes(), &created)

		lkRec := do(http.MethodGet, "/v1/sandbox/create-keys/k-cold-1", "", "")
		if lkRec.Code != http.StatusOK {
			t.Fatalf("create-key lookup: %d %s", lkRec.Code, lkRec.Body.String())
		}
		var lk sandbox.CreateKeyView
		_ = json.Unmarshal(lkRec.Body.Bytes(), &lk)
		if lk.Sandbox.ID != created.ID {
			t.Fatalf("recovered ID %q != created ID %q", lk.Sandbox.ID, created.ID)
		}

		dRec := do(http.MethodDelete, "/v1/sandboxes/"+created.ID, "", "")
		if dRec.Code != http.StatusOK || !strings.Contains(dRec.Body.String(), `"cancelled"`) {
			t.Fatalf("delete queued: %d %s", dRec.Code, dRec.Body.String())
		}

		// Verify sandboxSvc.Run cancels cleanly before store.Close().
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			sandboxSvc.Run(runCtx)
		}()
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("sandboxSvc.Run did not shut down cleanly on context cancel")
		}

		// Verify SandboxInternetEnabled wires through assembleSandboxService without Gateway.
		cfg.SandboxInternetEnabled = true
		cfg.SandboxCallers[0].AllowInternet = true
		inetSvc, err := assembleSandboxService(ctx, cfg, store, k8sClient, nil, logger)
		if err != nil {
			t.Fatalf("assembleSandboxService with internet enabled: %v", err)
		}
		caps, err := inetSvc.Capabilities("caller-cold")
		if err != nil || len(caps.AllowedNetworks) != 2 || caps.AllowedNetworks[0] != sandbox.NetworkNone || caps.AllowedNetworks[1] != sandbox.NetworkInternet {
			t.Fatalf("assembled internet capabilities = %+v err=%v", caps, err)
		}
	})
}
