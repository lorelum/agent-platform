package usecase_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"sync"
	"testing"
	"time"

	storage "github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/native/codex"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

// catalogOperator records orchestration intent; client-go fake tests cover actual resource writes.
type catalogOperator struct {
	*fakeOperator
	mu           sync.Mutex
	seq          []string
	reconcileErr error
}

func (o *catalogOperator) ReconcileConfig(_ context.Context, spec environment.WorkerSpec) (environment.ReconcileResult, error) {
	o.mu.Lock()
	o.seq = append(o.seq, "config")
	err := o.reconcileErr
	o.mu.Unlock()
	if err != nil {
		return environment.ReconcileResult{}, err
	}
	return environment.ReconcileResult{Refs: refsFor(spec), Changed: true, ConfigMapChanged: true}, nil
}

func (o *catalogOperator) Restart(_ context.Context, _ environment.ObjectRefs) error {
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

func refsFor(spec environment.WorkerSpec) environment.ObjectRefs {
	return environment.ObjectRefs{Namespace: spec.Namespace, Deployment: spec.ContainerID, Service: spec.ContainerID, ConfigMap: spec.ContainerID + "-config"}
}

type fakeReloader struct {
	mu     sync.Mutex
	calls  int
	result *codex.CatalogActivation
	err    error
}

func (f *fakeReloader) ReloadCatalog(_ context.Context, containerID, catalogSHA256 string) (*codex.CatalogActivation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.result, f.err
}

func (f *fakeReloader) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type countingWaiter struct {
	mu    sync.Mutex
	calls int
}

func (w *countingWaiter) WaitReady(context.Context, environment.ObjectRefs) error {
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
	profile := &agentconfig.CatalogProfile{ID: id, Framework: "codex", Name: "直连模型", DataJSON: `{"entries":[{"displayName":"GPT-5.6 Luna","model":"gpt-5.6-luna","contextWindow":400000,"reasoningLevels":["low","medium","high"]}]}`}
	if err := store.CreateCatalogProfile(context.Background(), profile); err != nil {
		t.Fatal(err)
	}
}

// Projection uses accepted instance bytes, not the current library profile.
func TestWorkerSpecProjectsCatalogProfile(t *testing.T) {
	store := openLifecycleStore(t)
	seedProfile(t, store, "prof-direct")
	ctx := context.Background()
	if err := createFixtureContainer(store, ctx, &environment.Container{ID: "ctr-bound", Name: "bound", Framework: "codex", Status: "running", ConfigJSON: "{}", CatalogProfileID: "prof-direct"}); err != nil {
		t.Fatal(err)
	}
	creator, _ := newLifecycleServices(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)

	bound, _, _, err := creator.PrepareProjection(ctx, mustContainer(t, store, "ctr-bound"), codexProjectionAgents())
	if err != nil {
		t.Fatal(err)
	}
	profile, err := store.GetCatalogProfile(ctx, "prof-direct")
	if err != nil {
		t.Fatal(err)
	}
	profile.DataJSON = `{"entries":[{"displayName":"Changed","model":"changed","contextWindow":123,"reasoningLevels":["low"]}]}`
	if err := store.UpdateCatalogProfile(ctx, profile.ID, &profile); err != nil {
		t.Fatal(err)
	}
	again, _, _, err := creator.PrepareProjection(ctx, mustContainer(t, store, "ctr-bound"), codexProjectionAgents())
	if err != nil || again.ModelCatalogJSON != bound.ModelCatalogJSON {
		t.Fatal("source edit changed accepted catalog projection")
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
	if err := json.Unmarshal([]byte(bound.ModelCatalogJSON), &doc); err != nil {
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
}

func TestAcceptedCatalogFailsClosedWhenMissing(t *testing.T) {
	store := openLifecycleStore(t)
	creator, _ := newLifecycleServices(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	if _, _, _, err := creator.PrepareProjection(context.Background(), environment.Container{ID: "missing", Framework: "codex", CatalogProfileID: "prof-codex"}, codexProjectionAgents()); err == nil {
		t.Fatal("recovery silently read a mutable source or default")
	}
}

// TestActivateValidationRejects 受理段快速失败：非 running / profile 缺失 /
// framework 不匹配 / 坏 data_json——同步报错且不启动后台链。
func TestActivateValidationRejects(t *testing.T) {
	store := openLifecycleStore(t)
	seedProfile(t, store, "prof-codex")
	ctx := context.Background()
	if err := createFixtureContainer(store, ctx, &environment.Container{ID: "ctr-creating", Name: "c", Framework: "codex", Status: "creating", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := createFixtureContainer(store, ctx, &environment.Container{ID: "ctr-run", Name: "r", Framework: "codex", Status: "running", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	// review #112 F1：零值字段条目——Parse 放行、只有全深度 Render 才拦的形态
	if err := store.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: "prof-zero", Framework: "codex", Name: "zero", DataJSON: `{"entries":[{"displayName":"","model":"","contextWindow":0,"reasoningLevels":[]}]}`}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: "prof-bad", Framework: "codex", Name: "bad", DataJSON: `{}`}); err != nil {
		t.Fatal(err)
	}
	_, _, app := newLifecycleServicesWithConfig(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil, nil, nil, nil)

	if err := app.ActivateCatalogProfile(ctx, "ctr-creating", "prof-codex", "op-test"); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("非 running 期望 ErrConflict，got %v", err)
	}
	if err := app.ActivateCatalogProfile(ctx, "ctr-run", "prof-missing", "op-test"); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("缺失 profile 期望 ErrNotFound，got %v", err)
	}
	if err := app.ActivateCatalogProfile(ctx, "ctr-run", "prof-bad", "op-test"); !errors.Is(err, codex.ErrInvalidSpec) {
		t.Fatalf("空条目 data_json 期望受理拒绝，got %v", err)
	}
	if err := app.ActivateCatalogProfile(ctx, "ctr-run", "prof-zero", "op-test"); !errors.Is(err, codex.ErrInvalidSpec) {
		t.Fatalf("零值字段条目期望受理拒绝（全深度校验），got %v", err)
	}
	if err := createFixtureContainer(store, ctx, &environment.Container{ID: "ctr-omp", Name: "omp", Framework: "omp", Status: "running", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: "prof-omp", Framework: "omp", Name: "omp", DataJSON: `{}`}); err != nil {
		t.Fatal(err)
	}
	if err := app.ActivateCatalogProfile(ctx, "ctr-omp", "prof-omp", "op-test"); !errors.Is(err, apperr.ErrConflict) {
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
			store, path := openLifecycleStorePath(t)
			users, err := accounts.NewWithMinCostForTest(store)
			if err != nil {
				t.Fatal(err)
			}
			actor, err := users.Initialize(context.Background(), "operator", rand.Text())
			if err != nil {
				t.Fatal(err)
			}
			ctx := accounts.WithAccess(context.Background(), accounts.Access{ActorID: actor.ID, OwnerID: actor.ID})
			if err := store.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: "prof-a", Framework: "codex", Name: "direct", DataJSON: `{"entries":[{"displayName":"Model","model":"model","contextWindow":123,"reasoningLevels":["low"]}]}`}); err != nil {
				t.Fatal(err)
			}
			if err := createFixtureContainer(store, ctx, &environment.Container{ID: "ctr-run", Name: "runner", Framework: "codex", Status: "running", ConfigJSON: "{}"}); err != nil {
				t.Fatal(err)
			}
			op := &catalogOperator{fakeOperator: &fakeOperator{}}
			if outcome == "config failure" {
				op.reconcileErr = errors.New("api down")
			}
			waiter := &countingWaiter{}
			reg := &fakeRegistrar{}
			reloader := &fakeReloader{result: &codex.CatalogActivation{
				File:        codex.ActivationOutcome{Status: "succeeded"},
				Discovery:   codex.ActivationOutcome{Status: "succeeded"},
				Directories: []codex.DirectoryActivation{{CWD: "/workspace", ActivationOutcome: codex.ActivationOutcome{Status: "succeeded"}}},
				Sessions:    []codex.SessionActivation{},
			}}
			if outcome == "worker failure" {
				reloader.err = errors.New("worker failure")
			}
			var catalog agentconfig.CatalogReloader
			if outcome != "missing reloader" {
				catalog = reloader
			}
			_, lifecycle, app := newLifecycleServicesWithConfig(store, op, waiter, reg, lifecycleConfig(), nil, nil, catalog, nil)
			// Force the detached chain to run only after the request is canceled.
			requestCtx, cancel := context.WithCancel(ctx)
			unlock := lifecycle.Lock("ctr-run")
			err = app.ActivateCatalogProfile(requestCtx, "ctr-run", "prof-a", "op-test")
			cancel()
			unlock()
			if err != nil {
				t.Fatal(err)
			}
			wantAction := agentconfig.CatalogFailedAction
			if outcome == "success" {
				wantAction = agentconfig.CatalogActivatedAction
			}
			deadline := time.NewTimer(5 * time.Second)
			defer deadline.Stop()
			tick := time.NewTicker(time.Millisecond)
			defer tick.Stop()
			for {
				record, found, err := store.LatestCatalogActivationByOperation(ctx, "ctr-run", "op-test")
				if err != nil {
					t.Fatal(err)
				}
				if found && record.Action != agentconfig.CatalogAcceptedAction {
					if record.Action != wantAction {
						t.Fatalf("activation outcome %s: %+v", outcome, record)
					}
					break
				}
				select {
				case <-deadline.C:
					t.Fatal("catalog activation did not complete")
				case <-tick.C:
				}
			}
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for _, action := range []string{agentconfig.CatalogAcceptedAction, wantAction} {
				var who string
				if err := db.QueryRow("SELECT who FROM audit_logs WHERE target=? AND action=?", "container:ctr-run", action).Scan(&who); err != nil {
					t.Fatal(err)
				}
				if who != actor.ID {
					t.Fatalf("%s actor=%q, want %q", action, who, actor.ID)
				}
			}
			if outcome == "config failure" && reloader.callCount() != 0 {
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

func mustContainer(t *testing.T, store *storage.Store, id string) environment.Container {
	t.Helper()
	c, err := store.GetContainer(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestPreparedNativeDefaultsFollowSelectedAgents(t *testing.T) {
	store := openLifecycleStore(t)
	creator, _ := newLifecycleServices(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	ctx := context.Background()
	if err := createFixtureContainer(store, ctx, &environment.Container{ID: "ctr-selection", Name: "selection", Framework: "codex", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	service := agentconfig.New(store, newResidentOMPSecrets())
	profile, err := service.Create(ctx, agentconfig.WriteRequest{Name: "projection", ConfigYAML: "{}\n", ModelsYAML: residentModelsYAML})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := service.Resolve(ctx, profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetAppliedOMPConfig(ctx, "ctr-selection", &agentconfig.AppliedOMPInput{
		ConfigID: snapshot.ConfigID, Version: snapshot.Version, ConfigYAML: snapshot.ConfigYAML,
		ModelsYAML: snapshot.ModelsYAML, ConfigSHA256: snapshot.ConfigSHA256, ModelsSHA256: snapshot.ModelsSHA256,
	}); err != nil {
		t.Fatal(err)
	}
	for _, names := range [][]string{{"codex"}, {"codex", "omp"}, {"omp"}} {
		agents := map[string]environment.ResidentImage{}
		for _, name := range names {
			agents[name] = environment.ResidentImage{}
		}
		container := mustContainer(t, store, "ctr-selection")
		if len(names) == 1 && names[0] == "omp" {
			// An unselected agent's stale catalog binding must not block OMP startup.
			container.CatalogProfileID = "missing-codex-profile"
		}
		got, _, _, err := creator.PrepareProjection(context.Background(), container, agents)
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

func codexProjectionAgents() map[string]environment.ResidentImage {
	return map[string]environment.ResidentImage{"codex": {}}
}
