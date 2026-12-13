package skills_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/workerops"
	. "github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	skillhub "github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
)

type controlledSkillsRuntime struct {
	apply           func(context.Context, string, SkillsRequest) (SkillsResult, error)
	receipt         *SkillReceipt
	inspect         func()
	inspectionError error
	calls           int
}

func (r *controlledSkillsRuntime) Call(ctx context.Context, id, method string, params any) (json.RawMessage, error) {
	switch method {
	case "skills/inspect":
		if r.inspect != nil {
			r.inspect()
		}
		if r.inspectionError != nil {
			return nil, r.inspectionError
		}
		return json.Marshal(SkillsInspection{Providers: []string{"codex"}, Receipt: r.receipt})
	case "skills/apply":
		req, ok := params.(SkillsRequest)
		if !ok {
			return nil, errors.New("unexpected skills request")
		}
		r.calls++
		result, err := r.apply(ctx, id, req)
		if err != nil {
			return nil, err
		}
		return json.Marshal(result)
	default:
		return nil, errors.New("unexpected skills method")
	}
}
func seedSkills(t *testing.T, store *sqlite.Store) Skill {
	t.Helper()
	ctx := context.Background()
	hub := skillhub.New(store)
	files := []skillhub.File{{Path: "demo/SKILL.md", Mode: 0644, Data: []byte("original")}, {Path: "demo/references/helper", Mode: 0644, Data: []byte("helper")}}
	candidates, err := skillhub.Candidates(files)
	if err != nil {
		t.Fatal(err)
	}
	values, err := hub.Import(ctx, files, skillhub.Source{Kind: "upload"}, []skillhub.Selection{{Path: "demo", Digest: candidates[0].Digest, Name: "Demo", Directory: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	for id, members := range map[string][]string{"selected": {values[0].ID}, "empty": {}} {
		if _, err = store.SaveSkillTemplate(ctx, SkillTemplate{ID: id, Name: id, Members: members}, 0); err != nil {
			t.Fatal(err)
		}
	}
	return values[0]
}
func seedSkillsWorker(t *testing.T, store *sqlite.Store, id string, initial *SkillInitialization) {
	t.Helper()
	combination := fixtureCombination()
	raw, err := json.Marshal(environment.K8sRefs{Complete: true, Combination: &combination, VolumeClaims: map[string]string{"worker-content": "original-content"}})
	if err != nil {
		t.Fatal(err)
	}
	if initial == nil {
		err = store.RegisterEnvironment(context.Background(), &environment.Container{ID: id, Name: id, Framework: "codex", Status: "running", K8sRefsJSON: string(raw), ConfigJSON: "{}"})
	} else {
		_, _, err = store.CreateContainerIdempotent(context.Background(), &usecase.CreateEnvironmentInput{Container: environment.Container{ID: id, Name: id, Framework: "codex"}, ResidentAgents: []string{"codex"}, InitialSkills: initial}, "create-"+id, "hash", 0)
		if err == nil {
			err = store.SetContainerStatus(context.Background(), id, "running")
		}
	}
	if err != nil {
		t.Fatal(err)
	}
}
func TestSkillsUnknownResponsibilityAndStaleConfirmation(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	seedSkills(t, store)
	seedSkillsWorker(t, store, "worker", nil)
	creator, creatorRuntime, creatorLock := newTestApplication(store)
	_ = creatorRuntime
	_ = creatorLock
	runtime := &controlledSkillsRuntime{}
	creatorRuntime.current = runtime
	preview, err := creator.SkillsPreview(ctx, "worker", "selected", false)
	if err != nil {
		t.Fatal(err)
	}
	runtime.apply = func(_ context.Context, id string, req SkillsRequest) (SkillsResult, error) {
		state, e := store.GetContainerSkills(ctx, id)
		if e != nil || len(state.Directories) != 1 || state.Directories[0] != "demo" {
			t.Fatalf("responsibility not durable before dispatch: %+v %v", state, e)
		}
		return SkillsResult{}, workerops.ErrConnectionLost
	}
	if _, err = creator.InjectSkills(ctx, "worker", "selected", preview.Confirmation, false); err != nil {
		t.Fatal(err)
	}
	unlock := creatorLock.Lock("worker")
	unlock()
	state, err := store.GetContainerSkills(ctx, "worker")
	if err != nil || state.Operation.Status != "unknown" || len(state.Directories) != 1 {
		t.Fatalf("unknown responsibility lost: %+v %v", state, err)
	}
	empty, err := creator.SkillsPreview(ctx, "worker", "empty", false)
	if err != nil {
		t.Fatal(err)
	}
	runtime.apply = func(_ context.Context, _ string, req SkillsRequest) (SkillsResult, error) {
		return SkillsResult{Items: []SkillOutcome{}}, nil
	}
	if _, err = creator.InjectSkills(ctx, "worker", "empty", empty.Confirmation, false); err != nil {
		t.Fatal(err)
	}
	unlock = creatorLock.Lock("worker")
	unlock()
	state, err = store.GetContainerSkills(ctx, "worker")
	if err != nil || len(state.Directories) != 1 || state.Directories[0] != "demo" {
		t.Fatalf("empty batch lost prior responsibility: %+v %v", state, err)
	}
	if _, err = creator.InjectSkills(ctx, "worker", "empty", empty.Confirmation, false); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("stale scope confirmation accepted: %v", err)
	}
	if runtime.calls != 2 {
		t.Fatalf("stale confirmations dispatched an apply: %d total", runtime.calls)
	}
}

func TestSkillsAcceptanceRechecksPreviewAfterInspection(t *testing.T) {
	for _, change := range []string{"member", "target revision"} {
		for _, duringInspect := range []bool{false, true} {
			phase := "before inspect"
			if duringInspect {
				phase = "during inspect"
			}
			t.Run(change+"/"+phase, func(t *testing.T) {
				ctx := t.Context()
				store := openLifecycleStore(t)
				skill := seedSkills(t, store)
				const worker = "worker"
				seedSkillsWorker(t, store, worker, nil)
				app, slot, locks := newTestApplication(store)
				runtime := &controlledSkillsRuntime{apply: func(context.Context, string, SkillsRequest) (SkillsResult, error) {
					return SkillsResult{}, workerops.ErrConnectionLost
				}}
				slot.current = runtime
				preview, err := app.SkillsPreview(ctx, worker, "selected", false)
				if err != nil {
					t.Fatal(err)
				}
				changeInput := func() {
					var err error
					if change == "member" {
						skill.Content, err = json.Marshal([]File{{Path: "SKILL.md", Mode: 0644, Data: []byte("updated")}})
						if err != nil {
							t.Fatal(err)
						}
						skill.Digest = Hash(skill.Content)
						_, err = store.SaveSkills(ctx, []Skill{skill})
					} else {
						cfg, revision, getErr := store.GetDesiredConfig(ctx, worker)
						if getErr != nil {
							t.Fatal(getErr)
						}
						_, err = store.SetDesiredConfigIfRevision(ctx, worker, revision, cfg)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				inspected := false
				runtime.inspect = func() {
					inspected = true
					if duringInspect {
						changeInput()
					}
				}
				if !duringInspect {
					changeInput()
				}
				_, err = app.InjectSkills(ctx, worker, "selected", preview.Confirmation, false)
				unlock := locks.Lock(worker)
				unlock()
				if !errors.Is(err, apperr.ErrConfirmationExpired) || inspected != duringInspect || runtime.calls != 0 {
					t.Fatalf("stale confirmation: err=%v inspected=%v applies=%d", err, inspected, runtime.calls)
				}
				state, err := store.GetContainerSkills(ctx, worker)
				if err != nil || state.Revision != 0 || state.Operation != nil {
					t.Fatalf("rejected apply left accepted state: %+v %v", state, err)
				}
			})
		}
	}
}
func TestSkillsAcceptedLockHeldThroughExecution(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	seedSkills(t, store)
	seedSkillsWorker(t, store, "locked", nil)
	creator, creatorRuntime, creatorLock := newTestApplication(store)
	_ = creatorRuntime
	_ = creatorLock
	started, release := make(chan struct{}), make(chan struct{})
	var delivered SkillsRequest
	runtime := &controlledSkillsRuntime{apply: func(_ context.Context, _ string, req SkillsRequest) (SkillsResult, error) {
		delivered = req
		close(started)
		<-release
		return SkillsResult{}, workerops.ErrConnectionLost
	}}
	creatorRuntime.current = runtime
	preview, err := creator.SkillsPreview(ctx, "locked", "selected", false)
	if err != nil {
		t.Fatal(err)
	}
	operation, err := creator.InjectSkills(ctx, "locked", "selected", preview.Confirmation, false)
	if err != nil {
		t.Fatal(err)
	}
	<-started
	waitCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err = creator.InjectSkills(waitCtx, "locked", "selected", preview.Confirmation, false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("overlapping writer was not cancelled before acceptance: %v", err)
	}
	close(release)
	unlock := creatorLock.Lock("locked")
	unlock()
	if delivered.Digest != preview.Snapshot.Digest || delivered.Package != preview.Snapshot.Package || operation.Digest != delivered.Digest {
		t.Fatal("worker delivery differs from the confirmed package or digest")
	}
	if operation.Status != "accepted" || operation.Items[0].Status != "unknown" {
		t.Fatalf("accepted response mutated after background execution: %+v", operation)
	}
}
func TestSkillsInitialReceiptRecoveryNeverRewritesAndUnknownNeverReplays(t *testing.T) {
	for _, receiptPresent := range []bool{false, true} {
		t.Run(map[bool]string{true: "complete-receipt", false: "missing-receipt"}[receiptPresent], func(t *testing.T) {
			ctx := context.Background()
			store := openLifecycleStore(t)
			skill := seedSkills(t, store)
			creator, creatorRuntime, creatorLock := newTestApplication(store)
			_ = creatorRuntime
			_ = creatorLock
			preview, err := creator.InitialSkillsPreview(ctx, "selected")
			if err != nil {
				t.Fatal(err)
			}
			initial, err := creator.PrepareInitialSkills(ctx, "selected", preview.Confirmation)
			if err != nil {
				t.Fatal(err)
			}
			seedSkillsWorker(t, store, "initial", initial)
			// Platform edits cannot replace the already accepted initial package.
			skill.Content, err = json.Marshal([]skillhub.File{{Path: "SKILL.md", Mode: 0644, Data: []byte("updated")}})
			if err != nil {
				t.Fatal(err)
			}
			skill.Digest = skillhub.Hash(skill.Content)
			if _, err = store.SaveSkills(ctx, []Skill{skill}); err != nil {
				t.Fatal(err)
			}
			runtime := &controlledSkillsRuntime{}
			runtime.apply = func(_ context.Context, _ string, req SkillsRequest) (SkillsResult, error) {
				if req.Package != initial.Package || req.Digest != initial.Snapshot.Digest {
					t.Fatal("accepted bytes changed")
				}
				if receiptPresent {
					runtime.receipt = &SkillReceipt{ID: initial.ID, Digest: initial.Snapshot.Digest}
				}
				return SkillsResult{}, workerops.ErrConnectionLost
			}
			creatorRuntime.current = runtime
			creator.CheckInitialSkills(ctx, "initial")
			restarted, restartedRuntime, restartedLock := newTestApplication(store)
			_ = restartedRuntime
			_ = restartedLock
			restartedRuntime.current = runtime
			restarted.CheckInitialSkills(ctx, "initial")
			restarted.CheckInitialSkills(ctx, "initial")
			state, err := store.GetContainerSkills(ctx, "initial")
			if err != nil {
				t.Fatal(err)
			}
			want := "unknown"
			if receiptPresent {
				want = "completed"
			}
			if state.Initial.Status != want || runtime.calls != 1 {
				t.Fatalf("receipt recovery rewrote or lied: %+v calls=%d", state.Initial, runtime.calls)
			}
			confirmed, err := restarted.SkillsPreview(ctx, "initial", "selected", false)
			if err != nil {
				t.Fatal(err)
			}
			restarted.CheckInitialSkills(ctx, "initial")
			refreshed, err := restarted.SkillsPreview(ctx, "initial", "selected", false)
			if err != nil || confirmed.Confirmation != refreshed.Confirmation {
				t.Fatalf("read-only initial accounting invalidated explicit confirmation: %v", err)
			}
		})
	}
}

func TestSkillsOrphanedManualOperationBecomesUnknownWithoutReplay(t *testing.T) {
	for _, pending := range []string{"accepted", "dispatched"} {
		t.Run(pending, func(t *testing.T) {
			ctx := context.Background()
			store := openLifecycleStore(t)
			seedSkills(t, store)
			seedSkillsWorker(t, store, "orphaned", nil)
			state, err := store.GetContainerSkills(ctx, "orphaned")
			if err != nil {
				t.Fatal(err)
			}
			state.Directories = []string{"demo"}
			state.Operation = &SkillOperation{ID: "manual-before-restart", Status: pending, Items: []SkillOutcome{{Directory: "demo", Action: "replace", Status: "unknown"}}}
			snapshot, err := skillhub.New(store).Resolve(ctx, "selected")
			if err != nil {
				t.Fatal(err)
			}
			if err = store.AcceptContainerSkills(ctx, "orphaned", state.Revision, 0, snapshot, state); err != nil {
				t.Fatal(err)
			}
			runtime := &controlledSkillsRuntime{}
			restarted, restartedRuntime, restartedLock := newTestApplication(store)
			_ = restartedRuntime
			_ = restartedLock
			restartedRuntime.current = runtime
			restarted.CheckInitialSkills(ctx, "orphaned")
			state, err = store.GetContainerSkills(ctx, "orphaned")
			if err != nil || state.Operation.Status != "unknown" || runtime.calls != 0 {
				t.Fatalf("orphaned request replayed or left pending: %+v calls=%d err=%v", state.Operation, runtime.calls, err)
			}
			if len(state.Directories) != 1 || state.Directories[0] != "demo" {
				t.Fatalf("orphaned write lost responsibility: %+v", state.Directories)
			}
		})
	}
}

func TestSkillsInitialInspectionErrorSettlesOperationWithoutReplay(t *testing.T) {
	for _, pending := range []string{"accepted", "dispatched"} {
		t.Run(pending, func(t *testing.T) {
			ctx := context.Background()
			store := openLifecycleStore(t)
			seedSkills(t, store)
			creator, creatorRuntime, creatorLock := newTestApplication(store)
			_ = creatorRuntime
			_ = creatorLock
			preview, err := creator.InitialSkillsPreview(ctx, "selected")
			if err != nil {
				t.Fatal(err)
			}
			initial, err := creator.PrepareInitialSkills(ctx, "selected", preview.Confirmation)
			if err != nil {
				t.Fatal(err)
			}
			seedSkillsWorker(t, store, "inspection-error", initial)
			state, err := store.GetContainerSkills(ctx, "inspection-error")
			if err != nil {
				t.Fatal(err)
			}
			state.Initial.Status = pending
			state.Directories = []string{"demo"}
			state.Operation = &SkillOperation{ID: initial.ID, Status: pending, Items: []SkillOutcome{{Directory: "demo", Action: "replace", Status: "unknown"}}}
			if err = store.SetContainerSkills(ctx, "inspection-error", state, state.Revision); err != nil {
				t.Fatal(err)
			}
			runtime := &controlledSkillsRuntime{inspectionError: &apperr.RPCError{Code: -32601, Message: "unavailable"}}
			creatorRuntime.current = runtime
			creator.CheckInitialSkills(ctx, "inspection-error")
			runtime.inspectionError = nil
			creator.CheckInitialSkills(ctx, "inspection-error")
			state, err = store.GetContainerSkills(ctx, "inspection-error")
			if err != nil {
				t.Fatal(err)
			}
			wantInitial := "unknown"
			if pending == "accepted" {
				wantInitial = "failed"
			}
			if state.Initial.Status != wantInitial || state.Operation.Status != "unknown" || state.Operation.Reason != "initialization-inspection-failed" || runtime.calls != 0 {
				t.Fatalf("initial recovery did not settle without replay: initial=%s operation=%+v apply_calls=%d", state.Initial.Status, state.Operation, runtime.calls)
			}
			if len(state.Directories) != 1 || state.Directories[0] != "demo" {
				t.Fatalf("lost cleanup responsibility: %+v", state.Directories)
			}

		})
	}
}

func TestSkillsRejectsInvalidOutcomeWithoutLosingCleanupResponsibility(t *testing.T) {
	valid := []SkillOutcome{{Directory: "demo", Action: "replace", Status: "succeeded"}}
	for _, tc := range []struct {
		name  string
		items []SkillOutcome
		valid bool
	}{
		{"valid", valid, true},
		{"directory", []SkillOutcome{{Directory: "other", Action: "replace", Status: "succeeded"}}, false},
		{"action", []SkillOutcome{{Directory: "demo", Action: "remove", Status: "succeeded"}}, false},
		{"status", []SkillOutcome{{Directory: "demo", Action: "replace", Status: "done"}}, false},
		{"missing", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := openLifecycleStore(t)
			seedSkills(t, store)
			seedSkillsWorker(t, store, "outcomes", nil)
			creator, creatorRuntime, creatorLock := newTestApplication(store)
			_ = creatorRuntime
			_ = creatorLock
			creatorRuntime.current = &controlledSkillsRuntime{apply: func(context.Context, string, SkillsRequest) (SkillsResult, error) {
				return SkillsResult{Items: tc.items}, nil
			}}
			state, err := store.GetContainerSkills(ctx, "outcomes")
			if err != nil {
				t.Fatal(err)
			}
			state.Directories = []string{"demo", "old"}
			preview, err := creator.SkillsPreview(ctx, "outcomes", "selected", false)
			if err != nil {
				t.Fatal(err)
			}
			if err = store.AcceptContainerSkills(ctx, "outcomes", state.Revision, 0, preview.Snapshot, state); err != nil {
				t.Fatal(err)
			}
			preview, err = creator.SkillsPreview(ctx, "outcomes", "selected", false)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = creator.InjectSkills(ctx, "outcomes", "selected", preview.Confirmation, false); err != nil {
				t.Fatal(err)
			}
			unlock := creatorLock.Lock("outcomes")
			unlock()

			state, err = store.GetContainerSkills(ctx, "outcomes")
			if err != nil {
				t.Fatal(err)
			}
			wantStatus := "unknown"
			if tc.valid {
				wantStatus = "completed"
			}
			if state.Operation.Status != wantStatus || len(state.Directories) != 2 {
				t.Fatalf("outcome validation changed: %+v", state)
			}
		})
	}
}

func TestSkillsBatchesAccumulateResponsibility(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	imported := seedSkills(t, store)
	seed, err := store.GetSkill(ctx, imported.ID)
	if err != nil {
		t.Fatal(err)
	}
	seedSkillsWorker(t, store, "batches", nil)
	for _, directory := range []string{"foo", "bar", "baz"} {
		skill := seed
		skill.ID, skill.Name, skill.Directory, skill.Revision = directory, directory, directory, 0
		if _, err := store.SaveSkills(ctx, []Skill{skill}); err != nil {
			t.Fatal(err)
		}
	}
	app, runtime, locks := newTestApplication(store)
	runtime.current = &controlledSkillsRuntime{apply: func(context.Context, string, SkillsRequest) (SkillsResult, error) {
		return SkillsResult{Items: []SkillOutcome{{Directory: "foo", Action: "replace", Status: "succeeded"}, {Directory: "bar", Action: "replace", Status: "succeeded"}}}, nil
	}}
	template, err := store.SaveSkillTemplate(ctx, SkillTemplate{ID: "batch", Name: "batch", Members: []string{"foo", "bar"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for batch, members := range [][]string{{"foo", "bar"}, {"bar", "baz"}} {
		if batch == 1 {
			template.Members = members
			if _, err = store.SaveSkillTemplate(ctx, template, template.Revision); err != nil {
				t.Fatal(err)
			}
			runtime.current = &controlledSkillsRuntime{apply: func(context.Context, string, SkillsRequest) (SkillsResult, error) {
				return SkillsResult{Items: []SkillOutcome{{Directory: "bar", Action: "replace", Status: "succeeded"}, {Directory: "baz", Action: "replace", Status: "succeeded"}}}, nil
			}}
		}
		preview, err := app.SkillsPreview(ctx, "batches", "batch", false)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(preview.Replace, members) {
			t.Fatalf("wrong batch preview: %+v", preview)
		}
		if _, err = app.InjectSkills(ctx, "batches", "batch", preview.Confirmation, false); err != nil {
			t.Fatal(err)
		}
		unlock := locks.Lock("batches")
		unlock()
		state, err := store.GetContainerSkills(ctx, "batches")
		want := []string{"foo", "bar"}
		if batch == 1 {
			want = append(want, "baz")
		}
		if err != nil || !slices.Equal(state.Directories, want) || state.Operation.Status != "completed" || len(state.Operation.Items) != 2 {
			t.Fatalf("batch responsibility/receipt: %+v %v", state, err)
		}
	}
}
