package resident

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/lorelum/agent-platform/internal/config"
	"github.com/lorelum/agent-platform/internal/skillhub"
	"github.com/lorelum/agent-platform/internal/storage"
	"github.com/lorelum/agent-platform/internal/workerops"
)

type controlledSkillsRuntime struct {
	apply           func(context.Context, string, workerops.SkillsRequest) (workerops.SkillsResult, error)
	receipt         *workerops.SkillReceipt
	inspectionError error
	calls           int
}

func (r *controlledSkillsRuntime) InspectSkills(context.Context, string) (workerops.SkillsInspection, error) {
	return workerops.SkillsInspection{Providers: []string{"codex"}, Receipt: r.receipt}, r.inspectionError
}
func (r *controlledSkillsRuntime) ApplySkills(ctx context.Context, id string, req workerops.SkillsRequest) (workerops.SkillsResult, error) {
	r.calls++
	return r.apply(ctx, id, req)
}
func seedSkills(t *testing.T, store *storage.Store) storage.Skill {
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
		if _, err = store.SaveSkillTemplate(ctx, storage.SkillTemplate{ID: id, Name: id, Members: members}, 0); err != nil {
			t.Fatal(err)
		}
	}
	return values[0]
}
func seedSkillsWorker(t *testing.T, store *storage.Store, id string, initial *storage.SkillInitialization) {
	t.Helper()
	combination := fixtureCombination()
	raw, err := json.Marshal(storage.K8sRefs{Complete: true, Combination: &combination, VolumeClaims: map[string]string{"worker-content": "original-content"}})
	if err != nil {
		t.Fatal(err)
	}
	if initial == nil {
		err = store.CreateContainer(context.Background(), &storage.Container{ID: id, Name: id, Framework: "codex", Status: "running", K8sRefsJSON: string(raw), ConfigJSON: "{}"})
	} else {
		_, _, err = store.CreateContainerIdempotent(context.Background(), &storage.Container{ID: id, Name: id, Framework: "codex", InitialSkills: initial}, "create-"+id, "hash", 0)
		if err == nil {
			err = store.SetContainerStatus(context.Background(), id, "running")
		}
	}
	if err != nil {
		t.Fatal(err)
	}
}
func TestSkillsUnknownNewMemberCleanupAndStaleConfirmation(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	skill := seedSkills(t, store)
	seedSkillsWorker(t, store, "worker", nil)
	creator := NewCreator(store, nil, nil, nil, &config.Config{}, nil)
	runtime := &controlledSkillsRuntime{}
	creator.SetSkillsRuntime(runtime)
	preview, err := creator.SkillsPreview(ctx, "worker", "selected", false)
	if err != nil {
		t.Fatal(err)
	}
	runtime.apply = func(_ context.Context, id string, req workerops.SkillsRequest) (workerops.SkillsResult, error) {
		state, e := store.GetContainerSkills(ctx, id)
		if e != nil || len(state.Directories) != 1 || state.Directories[0] != "demo" {
			t.Fatalf("responsibility not durable before dispatch: %+v %v", state, e)
		}
		return workerops.SkillsResult{}, workerops.ErrConnectionLost
	}
	if _, err = creator.InjectSkills(ctx, "worker", "selected", preview.Confirmation, false); err != nil {
		t.Fatal(err)
	}
	unlock := creator.ops.lock("worker")
	unlock()
	state, err := store.GetContainerSkills(ctx, "worker")
	if err != nil || state.Operation.Status != "unknown" || len(state.Directories) != 1 {
		t.Fatalf("unknown responsibility lost: %+v %v", state, err)
	}
	empty, err := creator.SkillsPreview(ctx, "worker", "empty", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(empty.Remove) != 1 || empty.Remove[0] != "demo" {
		t.Fatalf("unknown new directory absent from removal: %+v", empty)
	}
	runtime.apply = func(_ context.Context, _ string, req workerops.SkillsRequest) (workerops.SkillsResult, error) {
		if len(req.Remove) != 1 || req.Remove[0] != "demo" {
			t.Fatalf("wrong exact removal: %+v", req)
		}
		return workerops.SkillsResult{Items: []storage.SkillOutcome{{Directory: "demo", Action: "remove", Status: "succeeded"}}}, nil
	}
	if _, err = creator.InjectSkills(ctx, "worker", "empty", empty.Confirmation, false); err != nil {
		t.Fatal(err)
	}
	unlock = creator.ops.lock("worker")
	unlock()
	state, err = store.GetContainerSkills(ctx, "worker")
	if err != nil || len(state.Directories) != 0 {
		t.Fatalf("confirmed removal did not settle: %+v %v", state, err)
	}
	if _, err = creator.InjectSkills(ctx, "worker", "empty", empty.Confirmation, false); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("stale scope confirmation accepted: %v", err)
	}
	fresh, err := creator.SkillsPreview(ctx, "worker", "selected", false)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.RenameSkill(ctx, skill.ID, "Changed", skill.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err = creator.InjectSkills(ctx, "worker", "selected", fresh.Confirmation, false); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("stale member confirmation accepted: %v", err)
	}
}
func TestSkillsAcceptedLockHeldThroughExecution(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	seedSkills(t, store)
	seedSkillsWorker(t, store, "locked", nil)
	creator := NewCreator(store, nil, nil, nil, nil, nil)
	started, release := make(chan struct{}), make(chan struct{})
	runtime := &controlledSkillsRuntime{apply: func(context.Context, string, workerops.SkillsRequest) (workerops.SkillsResult, error) {
		close(started)
		<-release
		return workerops.SkillsResult{}, workerops.ErrConnectionLost
	}}
	creator.SetSkillsRuntime(runtime)
	preview, err := creator.SkillsPreview(ctx, "locked", "selected", false)
	if err != nil {
		t.Fatal(err)
	}
	operation, err := creator.InjectSkills(ctx, "locked", "selected", preview.Confirmation, false)
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if _, err = creator.InjectSkills(ctx, "locked", "selected", preview.Confirmation, false); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("overlapping accepted writer: %v", err)
	}
	close(release)
	unlock := creator.ops.lock("locked")
	unlock()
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
			creator := NewCreator(store, nil, nil, nil, nil, nil)
			preview, err := creator.InitialSkillsPreview(ctx, "selected")
			if err != nil {
				t.Fatal(err)
			}
			initial, err := creator.prepareInitialSkills(ctx, "selected", preview.Confirmation)
			if err != nil {
				t.Fatal(err)
			}
			seedSkillsWorker(t, store, "initial", initial)
			// Platform edits cannot replace the already accepted initial package.
			if err = store.RenameSkill(ctx, skill.ID, "Later platform name", 1); err != nil {
				t.Fatal(err)
			}
			runtime := &controlledSkillsRuntime{}
			runtime.apply = func(_ context.Context, _ string, req workerops.SkillsRequest) (workerops.SkillsResult, error) {
				if req.Package != initial.Package || req.Digest != initial.Snapshot.Digest {
					t.Fatal("accepted bytes changed")
				}
				if receiptPresent {
					runtime.receipt = &workerops.SkillReceipt{ID: initial.ID, Digest: initial.Snapshot.Digest}
				}
				return workerops.SkillsResult{}, workerops.ErrConnectionLost
			}
			creator.SetSkillsRuntime(runtime)
			creator.checkInitialSkills(ctx, "initial")
			restarted := NewCreator(store, nil, nil, nil, nil, nil)
			restarted.SetSkillsRuntime(runtime)
			restarted.checkInitialSkills(ctx, "initial")
			restarted.checkInitialSkills(ctx, "initial")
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
			restarted.checkInitialSkills(ctx, "initial")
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
			state.Operation = &storage.SkillOperation{ID: "manual-before-restart", Status: pending, Items: []storage.SkillOutcome{{Directory: "demo", Action: "replace", Status: "unknown"}}}
			snapshot, err := skillhub.New(store).Resolve(ctx, "selected")
			if err != nil {
				t.Fatal(err)
			}
			if err = store.AcceptContainerSkills(ctx, "orphaned", state.Revision, snapshot, state); err != nil {
				t.Fatal(err)
			}
			runtime := &controlledSkillsRuntime{}
			restarted := NewCreator(store, nil, nil, nil, nil, nil)
			restarted.SetSkillsRuntime(runtime)
			restarted.checkInitialSkills(ctx, "orphaned")
			state, err = store.GetContainerSkills(ctx, "orphaned")
			if err != nil || state.Operation.Status != "unknown" || runtime.calls != 0 {
				t.Fatalf("orphaned request replayed or left pending: %+v calls=%d err=%v", state.Operation, runtime.calls, err)
			}
			preview, err := restarted.SkillsPreview(ctx, "orphaned", "empty", false)
			if err != nil || len(preview.Remove) != 1 || preview.Remove[0] != "demo" {
				t.Fatalf("orphaned write lost cleanup responsibility: %+v %v", preview.Remove, err)
			}
		})
	}
}
