package resident

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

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
}

func (o *catalogOperator) ReconcileConfig(_ context.Context, spec k8s.WorkerSpec) (k8s.ReconcileResult, error) {
	o.mu.Lock()
	o.seq = append(o.seq, "config")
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

func refsFor(spec k8s.WorkerSpec) k8s.ObjectRefs {
	return k8s.ObjectRefs{Namespace: spec.Namespace, Deployment: spec.ContainerID, Service: spec.ContainerID, ConfigMap: spec.ContainerID + "-config"}
}

type fakeReloader struct {
	calls  int
	result *codex.CatalogActivation
	err    error
}

func (f *fakeReloader) ReloadCatalog(_ context.Context, containerID, catalogSHA256 string) (*codex.CatalogActivation, error) {
	f.calls++
	return f.result, f.err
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

	if err := creator.ActivateCatalogProfile(ctx, "ctr-creating", "prof-codex", "op-test"); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("非 running 期望 ErrConflict，got %v", err)
	}
	if err := creator.ActivateCatalogProfile(ctx, "ctr-run", "prof-missing", "op-test"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("缺失 profile 期望 ErrNotFound，got %v", err)
	}
	if err := creator.ActivateCatalogProfile(ctx, "ctr-run", "prof-bad", "op-test"); !errors.Is(err, codex.ErrInvalidSpec) {
		t.Fatalf("空条目 data_json 期望受理拒绝，got %v", err)
	}
	if err := creator.ActivateCatalogProfile(ctx, "ctr-run", "prof-zero", "op-test"); !errors.Is(err, codex.ErrInvalidSpec) {
		t.Fatalf("零值字段条目期望受理拒绝（全深度校验），got %v", err)
	}
	seedLifecycleImage(t, store, "pi", "ghcr.io/example/pi-worker", "baseline-v2.15")
	if err := createFixtureContainer(store, ctx, &storage.Container{ID: "ctr-pi", Name: "pi", Framework: "pi", Status: "running", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateCatalogProfile(ctx, &storage.CatalogProfile{ID: "prof-pi", Framework: "pi", Name: "pi", DataJSON: `{}`}); err != nil {
		t.Fatal(err)
	}
	if err := creator.ActivateCatalogProfile(ctx, "ctr-pi", "prof-pi", "op-test"); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("non-Codex catalog activation must be rejected: %v", err)
	}
	got, err := store.GetContainer(ctx, "ctr-run")
	if err != nil || got.CatalogProfileID != "" {
		t.Fatalf("受理失败不应写绑定: %+v err=%v", got, err)
	}
}

// All activation outcomes preserve the Pod and the persisted desired profile.
func TestActivatePreservesPod(t *testing.T) {
	for _, outcome := range []string{"success", "config failure", "missing reloader", "worker failure"} {
		t.Run(outcome, func(t *testing.T) {
			store := openLifecycleStore(t)
			seedProfile(t, store, "prof-a")
			ctx := context.Background()
			if err := createFixtureContainer(store, ctx, &storage.Container{ID: "ctr-run", Name: "runner", Framework: "codex", Status: "running", ConfigJSON: "{}"}); err != nil {
				t.Fatal(err)
			}
			op := &catalogOperator{fakeOperator: &fakeOperator{}}
			if outcome == "config failure" {
				op.reconcileErr = errors.New("api down")
			}
			waiter := &countingWaiter{}
			reg := &fakeRegistrar{}
			creator := NewCreator(store, op, waiter, reg, lifecycleConfig(), nil)
			reloader := &fakeReloader{result: &codex.CatalogActivation{
				File:        codex.ActivationOutcome{Status: "succeeded"},
				Discovery:   codex.ActivationOutcome{Status: "succeeded"},
				Directories: []codex.DirectoryActivation{{CWD: "/workspace", ActivationOutcome: codex.ActivationOutcome{Status: "succeeded"}}},
				Sessions:    []codex.SessionActivation{},
			}}
			if outcome == "worker failure" {
				reloader.err = errors.New("worker failure")
			}
			if outcome != "missing reloader" {
				creator.SetCatalogReloader(reloader)
			}
			err := creator.activateCatalogProfileChain("ctr-run", "prof-a", "")
			if (err == nil) != (outcome == "success") {
				t.Fatalf("activation outcome %s: %v", outcome, err)
			}
			if outcome == "config failure" && reloader.calls != 0 {
				t.Fatal("failed config delivery must not invoke native reload")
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

func TestPreparedNativeDefaultsFollowSelectedAgents(t *testing.T) {
	store := openLifecycleStore(t)
	creator := NewCreator(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	for _, names := range [][]string{{"codex"}, {"codex", "omp"}, {"omp"}} {
		agents := map[string]storage.ResidentImage{}
		for _, name := range names {
			agents[name] = storage.ResidentImage{}
		}
		container := storage.Container{ID: "ctr-selection", Framework: "codex"}
		if len(names) == 1 && names[0] == "omp" {
			// An unselected agent's stale catalog binding must not block OMP startup.
			container.CatalogProfileID = "missing-codex-profile"
		}
		got, err := creator.preparedConfig(context.Background(), container, agents)
		if err != nil {
			t.Fatal(err)
		}
		var defaults struct {
			Agents struct {
				Providers map[string]struct {
					Enabled bool `json:"enabled"`
				} `json:"providers"`
			} `json:"agents"`
		}
		if err := json.Unmarshal([]byte(got.PaseoConfigJSON), &defaults); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"codex", "omp"} {
			_, selected := agents[name]
			if defaults.Agents.Providers[name].Enabled != selected {
				t.Fatalf("%s default does not match selection %v", name, names)
			}
		}
		_, hasCodex := agents["codex"]
		if hasCodex != (got.ConfigTOML != "" && got.ModelCatalogJSON != "") {
			t.Fatalf("Codex inputs disagree with %v", names)
		}
	}
}
