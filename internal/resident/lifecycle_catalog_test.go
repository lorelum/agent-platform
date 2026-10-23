package resident

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/agents/codex"
	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/storage"
)

// catalogOperator records orchestration intent; client-go fake tests cover actual resource writes.
type catalogOperator struct {
	*fakeOperator
	mu           sync.Mutex
	seq          []string
	reconcileErr error
	lastSpec     k8s.WorkerSpec
}

func (o *catalogOperator) ReconcileConfig(_ context.Context, spec k8s.WorkerSpec) (k8s.ReconcileResult, error) {
	o.mu.Lock()
	o.seq = append(o.seq, "config")
	o.lastSpec = spec
	err := o.reconcileErr
	o.mu.Unlock()
	if err != nil {
		return k8s.ReconcileResult{}, err
	}
	return k8s.ReconcileResult{Refs: refsFor(spec), Changed: true, ConfigMapChanged: true}, nil
}

func (o *catalogOperator) Restart(_ context.Context, _ k8s.ObjectRefs) error {
	o.mu.Lock()
	o.seq = append(o.seq, "restart")
	o.mu.Unlock()
	return nil
}

func (o *catalogOperator) calls() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.seq...)
}

func (o *catalogOperator) spec() k8s.WorkerSpec {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.lastSpec
}

func refsFor(spec k8s.WorkerSpec) k8s.ObjectRefs {
	return k8s.ObjectRefs{Namespace: spec.Namespace, Deployment: spec.ContainerID, Service: spec.ContainerID, ConfigMap: spec.ContainerID + "-config"}
}

type fakeReloader struct {
	mu      sync.Mutex
	calls   int
	lastSHA string
	result  *codex.CatalogActivation
	err     error
}

func (f *fakeReloader) ReloadCatalog(_ context.Context, containerID, catalogSHA256 string) (*codex.CatalogActivation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastSHA = catalogSHA256
	return f.result, f.err
}

func (f *fakeReloader) snapshot() (int, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.lastSHA
}

type countingWaiter struct {
	mu    sync.Mutex
	calls int
}

func (w *countingWaiter) WaitReady(context.Context, k8s.ObjectRefs) error {
	w.mu.Lock()
	w.calls++
	w.mu.Unlock()
	return nil
}

func (w *countingWaiter) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.calls
}

func waitCalls(t *testing.T, seq func() []string, want ...string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if equalStrings(seq(), want) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("调用序=%v, want %v", seq(), want)
}

func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func seedProfile(t *testing.T, store *storage.Store, id string) {
	t.Helper()
	profile := &storage.CatalogProfile{ID: id, Framework: "codex", Name: "直连模型", DataJSON: `{"entries":[{"displayName":"GPT-5.6 Luna","model":"gpt-5.6-luna","contextWindow":400000,"reasoningLevels":["low","medium","high"]}]}`}
	if err := store.CreateCatalogProfile(context.Background(), profile); err != nil {
		t.Fatal(err)
	}
}

// TestWorkerSpecProjectsCatalogProfile workerSpec（provision/reconcile 共同
// 期望态入口）把绑定 profile 渲染进 ModelCatalogJSON；未绑定回落 baseline。
func TestWorkerSpecProjectsCatalogProfile(t *testing.T) {
	store := openLifecycleStore(t)
	seedProfile(t, store, "prof-direct")
	ctx := context.Background()
	if err := createFixtureContainer(store, ctx, &storage.Container{ID: "ctr-bound", Name: "bound", Framework: "codex", Status: "running", ConfigJSON: "{}", CatalogProfileID: "prof-direct"}); err != nil {
		t.Fatal(err)
	}
	if err := createFixtureContainer(store, ctx, &storage.Container{ID: "ctr-free", Name: "free", Framework: "codex", Status: "running", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	creator := NewCreator(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)

	bound, err := creator.workerSpec(ctx, mustContainer(t, store, "ctr-bound"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Models []struct {
			Slug    string `json:"slug"`
			Context int    `json:"context_window"`
			Levels  []struct {
				Effort      string `json:"effort"`
				Description string `json:"description"`
			} `json:"supported_reasoning_levels"`
			ApplyPatches any `json:"apply_patch_tool_type"`
		} `json:"models"`
	}
	if err := json.Unmarshal([]byte(bound.Config.ModelCatalogJSON), &doc); err != nil {
		t.Fatalf("渲染产物不是合法 JSON: %v", err)
	}
	if len(doc.Models) != 1 || doc.Models[0].Slug != "gpt-5.6-luna" || doc.Models[0].Context != 400000 || doc.Models[0].ApplyPatches != nil {
		t.Fatalf("profile 投影错: %+v", doc.Models)
	}
	// 档位对象形态（live 对拍：baseline 为 {effort,description} 数组）且保留输入序
	levels := doc.Models[0].Levels
	if len(levels) != 3 || levels[0].Effort != "low" || levels[2].Effort != "high" || levels[0].Description == "" {
		t.Fatalf("档位投影错: %+v", levels)
	}

	free, err := creator.workerSpec(ctx, mustContainer(t, store, "ctr-free"))
	if err != nil {
		t.Fatal(err)
	}
	if free.Config.ModelCatalogJSON != codex.DefaultConfig().ModelCatalogJSON {
		t.Fatal("未绑定容器应回落 baseline catalog")
	}
}

// TestWorkerSpecProfileFailClosed profile 缺失 / framework 漂移 / 坏
// data_json 均显式报错，不静默回落 baseline。
func TestWorkerSpecProfileFailClosed(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	seedProfile(t, store, "prof-codex")
	if err := store.CreateCatalogProfile(ctx, &storage.CatalogProfile{ID: "prof-bad", Framework: "codex", Name: "bad", DataJSON: `{"entries":[]}`}); err != nil {
		t.Fatal(err)
	}
	creator := NewCreator(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)

	if _, err := creator.workerSpec(ctx, storage.Container{ID: "ctr-x", Framework: "codex", CatalogProfileID: "prof-missing", K8sRefsJSON: fixtureTargetJSON(t)}); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("缺失 profile 期望 ErrNotFound，got %v", err)
	}
	seedLifecycleImage(t, store, "pi", "ghcr.io/example/pi-worker", "baseline-v2.15")
	pi := &storage.Container{ID: "ctr-x", Framework: "pi", CatalogProfileID: "prof-codex", K8sRefsJSON: fixtureTargetJSON(t)}
	if _, err := creator.workerSpec(ctx, *pi); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("framework 漂移期望 ErrConflict，got %v", err)
	}
	bad := storage.Container{ID: "ctr-x", Framework: "codex", CatalogProfileID: "prof-bad", K8sRefsJSON: fixtureTargetJSON(t)}
	if _, err := creator.workerSpec(ctx, bad); !errors.Is(err, codex.ErrInvalidSpec) {
		t.Fatalf("坏 data_json 期望 ErrInvalidSpec，got %v", err)
	}
}

// TestActivateMidChainFailureSurfaced CM patch 失败：DB 绑定保留（不自动
// 回滚）、无 restart/register（不静默半完成），失败显式暴露给调用方日志/审计。
func TestActivateMidChainFailureSurfaced(t *testing.T) {
	store := openLifecycleStore(t)
	seedProfile(t, store, "prof-a")
	ctx := context.Background()
	if err := createFixtureContainer(store, ctx, &storage.Container{ID: "ctr-run", Name: "runner", Framework: "codex", Status: "running", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	op := &catalogOperator{fakeOperator: &fakeOperator{}, reconcileErr: errors.New("api down")}
	reg := &fakeRegistrar{}
	creator := NewCreator(store, op, &countingWaiter{}, reg, lifecycleConfig(), nil)

	if err := creator.ActivateCatalogProfile(ctx, "ctr-run", "prof-a"); err != nil {
		t.Fatal(err) // 受理成功（202 语义），失败在后台链
	}
	waitCalls(t, op.calls, "config")
	time.Sleep(50 * time.Millisecond)
	got, err := store.GetContainer(ctx, "ctr-run")
	if err != nil || got.CatalogProfileID != "prof-a" {
		t.Fatalf("mid-chain 不回滚，绑定应保留: %+v err=%v", got, err)
	}
	if calls := op.calls(); len(calls) != 1 {
		t.Fatalf("CM patch 失败后不应继续链，调用序=%v", calls)
	}
	if registered, _ := reg.counts(); registered != 0 {
		t.Fatalf("不应重注册，register=%d", registered)
	}
}

// TestActivateValidationRejects 受理段快速失败：非 running / profile 缺失 /
// framework 不匹配 / 坏 data_json——同步报错且不启动后台链。
func TestActivateValidationRejects(t *testing.T) {
	store := openLifecycleStore(t)
	seedProfile(t, store, "prof-codex")
	ctx := context.Background()
	if err := createFixtureContainer(store, ctx, &storage.Container{ID: "ctr-creating", Name: "c", Framework: "codex", Status: "creating", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := createFixtureContainer(store, ctx, &storage.Container{ID: "ctr-run", Name: "r", Framework: "codex", Status: "running", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	// review #112 F1：零值字段条目——Parse 放行、只有全深度 Render 才拦的形态
	if err := store.CreateCatalogProfile(ctx, &storage.CatalogProfile{ID: "prof-zero", Framework: "codex", Name: "zero", DataJSON: `{"entries":[{"displayName":"","model":"","contextWindow":0,"reasoningLevels":[]}]}`}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateCatalogProfile(ctx, &storage.CatalogProfile{ID: "prof-bad", Framework: "codex", Name: "bad", DataJSON: `{}`}); err != nil {
		t.Fatal(err)
	}
	creator := NewCreator(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)

	if err := creator.ActivateCatalogProfile(ctx, "ctr-creating", "prof-codex"); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("非 running 期望 ErrConflict，got %v", err)
	}
	if err := creator.ActivateCatalogProfile(ctx, "ctr-run", "prof-missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("缺失 profile 期望 ErrNotFound，got %v", err)
	}
	if err := creator.ActivateCatalogProfile(ctx, "ctr-run", "prof-bad"); !errors.Is(err, codex.ErrInvalidSpec) {
		t.Fatalf("空条目 data_json 期望受理拒绝，got %v", err)
	}
	if err := creator.ActivateCatalogProfile(ctx, "ctr-run", "prof-zero"); !errors.Is(err, codex.ErrInvalidSpec) {
		t.Fatalf("零值字段条目期望受理拒绝（全深度校验），got %v", err)
	}
	seedLifecycleImage(t, store, "pi", "ghcr.io/example/pi-worker", "baseline-v2.15")
	if err := createFixtureContainer(store, ctx, &storage.Container{ID: "ctr-pi", Name: "pi", Framework: "pi", Status: "running", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateCatalogProfile(ctx, &storage.CatalogProfile{ID: "prof-pi", Framework: "pi", Name: "pi", DataJSON: `{}`}); err != nil {
		t.Fatal(err)
	}
	if err := creator.ActivateCatalogProfile(ctx, "ctr-pi", "prof-pi"); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("non-Codex catalog activation must be rejected: %v", err)
	}
	got, err := store.GetContainer(ctx, "ctr-run")
	if err != nil || got.CatalogProfileID != "" {
		t.Fatalf("受理失败不应写绑定: %+v err=%v", got, err)
	}
}

// TestActivateInPodReload（#174）：装配 CatalogReloader 时激活链走 pod 内热载
// ——无 pod 重建（restart/WaitReady/Register 全不触达），热载参数为渲染后
// catalog（= CM data 值）的 sha256（hash 生效闭环）。
func TestActivateInPodReload(t *testing.T) {
	store := openLifecycleStore(t)
	seedProfile(t, store, "prof-a")
	ctx := context.Background()
	if err := createFixtureContainer(store, ctx, &storage.Container{ID: "ctr-run", Name: "runner", Framework: "codex", Status: "running", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	op := &catalogOperator{fakeOperator: &fakeOperator{}}
	waiter := &countingWaiter{}
	reg := &fakeRegistrar{}
	reloader := &fakeReloader{result: &codex.CatalogActivation{File: codex.ActivationOutcome{Status: "succeeded"}}}
	creator := NewCreator(store, op, waiter, reg, lifecycleConfig(), nil)
	creator.SetCatalogReloader(reloader)

	if err := creator.ActivateCatalogProfile(ctx, "ctr-run", "prof-a"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if calls, _ := reloader.snapshot(); calls == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pod 内热载未被调用")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // 链应已完成（无后续 restart/wait/register）
	if calls := op.calls(); len(calls) != 1 {
		t.Fatalf("热载路径不应触发 pod 重建，调用序=%v", calls)
	}
	if waiter.count() != 0 {
		t.Fatalf("热载路径不应 WaitReady，count=%d", waiter.count())
	}
	if registered, _ := reg.counts(); registered != 0 {
		t.Fatalf("热载路径不应重注册，register=%d", registered)
	}
	// hash 闭环：参数与渲染期望态（Reconcile 收到的 CM 内容）一致
	_, sha := reloader.snapshot()
	if want := sha256Hex(op.spec().Config.ModelCatalogJSON); sha != want {
		t.Fatalf("hash 参数与渲染期望态不一致: got %s want %s", sha, want)
	}
}

// Catalog failure never escalates to destructive resource operations, including old workers.
func TestActivateFailurePreservesPod(t *testing.T) {
	for _, failure := range []string{"missing reloader", "worker failure"} {
		t.Run(failure, func(t *testing.T) {
			store := openLifecycleStore(t)
			seedProfile(t, store, "prof-a")
			ctx := context.Background()
			if err := createFixtureContainer(store, ctx, &storage.Container{ID: "ctr-run", Name: "runner", Framework: "codex", Status: "running", ConfigJSON: "{}"}); err != nil {
				t.Fatal(err)
			}
			op := &catalogOperator{fakeOperator: &fakeOperator{}}
			waiter := &countingWaiter{}
			reg := &fakeRegistrar{}
			creator := NewCreator(store, op, waiter, reg, lifecycleConfig(), nil)
			if failure != "missing reloader" {
				creator.SetCatalogReloader(&fakeReloader{err: errors.New(failure)})
			}
			if err := creator.activateCatalogProfileChain("ctr-run", "prof-a"); err == nil {
				t.Fatal("failure must not be success")
			}
			if calls := op.calls(); len(calls) != 1 || calls[0] != "config" {
				t.Fatalf("destructive operations: %v", calls)
			}
			if n, _ := reg.counts(); n != 0 || waiter.count() != 0 {
				t.Fatal("failure must not rebuild/wait/register")
			}
			if mustContainer(t, store, "ctr-run").CatalogProfileID != "prof-a" {
				t.Fatal("desired state must remain available for retry")
			}
		})
	}
}

func mustContainer(t *testing.T, store *storage.Store, id string) storage.Container {
	t.Helper()
	c, err := store.GetContainer(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
