package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/codex"
	"github.com/lorelum/agent-platform/internal/settings"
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
	path := filepath.Join(t.TempDir(), "cp.db")
	store, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	accountService, err := accounts.New(store)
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
	lifecycle := environment.NewService(store, operator, nil, nil, &config.Config{K8sNamespace: "agents"}, logger)
	configApp := agentconfig.NewApplication(store, nil, lifecycle, nil, nil)
	creator := controlplane.NewCreator(controlplane.CreatorDeps{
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
		store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "local.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		accountService, err := accounts.New(store)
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
	})

	t.Run("Admission enabled while Execution remains disabled", func(t *testing.T) {
		store, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "admission.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		accountService, err := accounts.New(store)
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
}
