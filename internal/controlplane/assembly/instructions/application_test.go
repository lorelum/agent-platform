package instructions_test

import (
	"context"
	"encoding/json"
	"errors"
	. "github.com/lorelum/agent-platform/internal/controlplane/assembly/instructions"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/adapters/workerops"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
)

type instructionFaultRuntime struct {
	receipt *instructionReceipt
	inspect func() error
	apply   func(instructionApply) (instructionResult, error)
	calls   int
}

func (r *instructionFaultRuntime) Call(_ context.Context, _ string, method string, params any) (json.RawMessage, error) {
	switch method {
	case "instructions/inspect":
		if r.inspect != nil {
			if err := r.inspect(); err != nil {
				return nil, err
			}
		}
		return json.Marshal(instructionInspection{Layout: strings.Repeat("a", 64), Receipt: r.receipt})
	case "instructions/apply":
		r.calls++
		raw, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		var req instructionApply
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		v, err := r.apply(req)
		if err != nil {
			return nil, err
		}
		return json.Marshal(v)
	default:
		return nil, errors.New("unexpected method")
	}
}
func TestInstructionConfirmationAndUnknownAreNotReplayed(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	seedSkillsWorker(t, store, "instructions", nil)
	v, err := store.SaveInstruction(ctx, Instruction{ID: "named", Name: "Shared coding", Agent: "codex", Content: "before"})
	if err != nil {
		t.Fatal(err)
	}
	c, cRuntime, cLock := newTestApplication(store)
	_ = cRuntime
	_ = cLock
	runtime := &instructionFaultRuntime{apply: func(req instructionApply) (instructionResult, error) {
		return instructionResult{}, workerops.ErrConnectionLost
	}}
	cRuntime.current = runtime
	req := InstructionRequest{Agent: "codex", ConfigID: v.ID}
	p, err := c.InstructionPreview(ctx, "instructions", req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = p.Confirmation
	v.Content = "after <>& 中文"
	v, err = store.SaveInstruction(ctx, v)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.ApplyInstruction(ctx, "instructions", req); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("stale content accepted: %v", err)
	}
	req.Agent = "omp"
	if _, err = c.InstructionPreview(ctx, "instructions", req); err == nil {
		t.Fatal("uninstalled/wrong agent accepted")
	}
	req.Agent = "codex"
	p, err = c.InstructionPreview(ctx, "instructions", req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = p.Confirmation
	runtime.apply = func(req instructionApply) (instructionResult, error) {
		state, e := store.GetContainerInstruction(ctx, "instructions", "codex")
		if e != nil || state.Operation.Status != "dispatched" || state.Snapshot == nil || state.Snapshot.Content != v.Content {
			t.Errorf("content not pinned before IO: %+v %v", state, e)
		}
		return instructionResult{}, workerops.ErrConnectionLost
	}
	accepted, err := c.ApplyInstruction(ctx, "instructions", req)
	if err != nil {
		t.Fatal(err)
	}
	unlock := cLock.Lock("instructions")
	unlock()
	if accepted.Status != "accepted" {
		t.Fatalf("accepted response mutated: %+v", accepted)
	}
	if err = store.DeleteInstruction(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	restarted, restartedRuntime, restartedLock := newTestApplication(store)
	_ = restartedRuntime
	_ = restartedLock
	restartedRuntime.current = runtime
	restarted.CheckInitialInstructions(ctx, "instructions")
	state, err := store.GetContainerInstruction(ctx, "instructions", "codex")
	if err != nil || state.Operation.Status != "unknown" || runtime.calls != 1 {
		t.Fatalf("unknown replayed: %+v calls=%d %v", state, runtime.calls, err)
	}
	clear, err := restarted.InstructionPreview(ctx, "instructions", InstructionRequest{Agent: "codex", Clear: true})
	if err != nil || clear.Snapshot != nil {
		t.Fatalf("explicit clear depends on deleted library: %+v %v", clear, err)
	}
}
func TestInitialInstructionPinsDeletedContentAndRecoversOnlyReceipt(t *testing.T) {
	for _, receipt := range []bool{false, true} {
		t.Run(map[bool]string{false: "no-receipt", true: "completed-receipt"}[receipt], func(t *testing.T) {
			ctx := context.Background()
			store := openLifecycleStore(t)
			v, err := store.SaveInstruction(ctx, Instruction{ID: "initial", Name: "Initial", Agent: "codex", Content: "accepted-original"})
			if err != nil {
				t.Fatal(err)
			}
			c, cRuntime, cLock := newTestApplication(store)
			_ = cRuntime
			_ = cLock
			p, err := c.InitialInstructionPreview(ctx, v.ID)
			if err != nil {
				t.Fatal(err)
			}
			initial, err := c.PrepareInitialInstructions(ctx, []InstructionSelection{{ConfigID: v.ID, Confirmation: p.Confirmation}}, []string{"codex"})
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = store.CreateContainerIdempotent(ctx, &usecase.CreateEnvironmentInput{Container: environment.Container{ID: "initial-worker", Name: "Initial worker", Framework: "codex"}, ResidentAgents: []string{"codex"}, InitialInstructions: initial}, "initial-instructions", "hash", 0)
			if err != nil {
				t.Fatal(err)
			}
			if err = store.SetContainerStatus(ctx, "initial-worker", "running"); err != nil {
				t.Fatal(err)
			}
			if err = store.DeleteInstruction(ctx, v.ID); err != nil {
				t.Fatal(err)
			}
			runtime := &instructionFaultRuntime{}
			runtime.apply = func(req instructionApply) (instructionResult, error) {
				if req.Content != "accepted-original" {
					t.Errorf("initial content changed: %q", req.Content)
				}
				if receipt {
					runtime.receipt = &instructionReceipt{ID: req.InitializationID, Digest: req.Digest}
				}
				return instructionResult{}, workerops.ErrConnectionLost
			}
			cRuntime.current = runtime
			c.CheckInitialInstructions(ctx, "initial-worker")
			restarted, restartedRuntime, restartedLock := newTestApplication(store)
			_ = restartedRuntime
			_ = restartedLock
			restartedRuntime.current = runtime
			restarted.CheckInitialInstructions(ctx, "initial-worker")
			restarted.CheckInitialInstructions(ctx, "initial-worker")
			state, err := store.GetContainerInstruction(ctx, "initial-worker", "codex")
			want := "unknown"
			if receipt {
				want = "completed"
			}
			if err != nil || state.Operation.Status != want || state.Name != v.Name || runtime.calls != 1 {
				t.Fatalf("recovery wrong: %+v calls=%d %v", state, runtime.calls, err)
			}
		})
	}
}

func TestInstructionUnknownFileOutcomeDoesNotBecomeFailure(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	seedSkillsWorker(t, store, "uncertain-file", nil)
	c, cRuntime, cLock := newTestApplication(store)
	_ = cRuntime
	_ = cLock
	runtime := &instructionFaultRuntime{apply: func(instructionApply) (instructionResult, error) {
		return instructionResult{File: "unknown", Reason: "file-operation-unconfirmed"}, nil
	}}
	cRuntime.current = runtime
	req := InstructionRequest{Agent: "codex", Clear: true}
	p, err := c.InstructionPreview(ctx, "uncertain-file", req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = p.Confirmation
	if _, err = c.ApplyInstruction(ctx, "uncertain-file", req); err != nil {
		t.Fatal(err)
	}
	unlock := cLock.Lock("uncertain-file")
	unlock()
	state, err := store.GetContainerInstruction(ctx, "uncertain-file", "codex")
	if err != nil || state.Operation.Status != "unknown" || state.Operation.File != "unknown" {
		t.Fatalf("uncertain file reported as definite failure: %+v %v", state, err)
	}
}

func TestInstructionRejectsRevisionChangedDuringConfirmation(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	seedSkillsWorker(t, store, "confirmation-race", nil)
	c, cRuntime, cLock := newTestApplication(store)
	_ = cRuntime
	_ = cLock
	runtime := &instructionFaultRuntime{apply: func(instructionApply) (instructionResult, error) {
		return instructionResult{File: "succeeded"}, nil
	}}
	cRuntime.current = runtime
	req := InstructionRequest{Agent: "codex", Clear: true}
	preview, err := c.InstructionPreview(ctx, "confirmation-race", req)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = preview.Confirmation
	runtime.inspect = func() error {
		_, err := store.SetDesiredConfigIfRevision(ctx, "confirmation-race", 0, environment.DesiredConfig(`{"changedDuringConfirmation":true}`))
		return err
	}
	_, err = c.ApplyInstruction(ctx, "confirmation-race", req)
	// Wait for a wrongly accepted operation before inspecting its effects.
	unlock := cLock.Lock("confirmation-race")
	unlock()
	if !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("changed environment accepted with old confirmation: %v", err)
	}
	state, err := store.GetContainerInstruction(ctx, "confirmation-race", "codex")
	if err != nil || state.Revision != 0 || runtime.calls != 0 {
		t.Fatalf("stale confirmation persisted or dispatched: %+v calls=%d %v", state, runtime.calls, err)
	}
}

func TestInstructionNameSurvivesWriteAndFollowsReplacementAndClear(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	seedSkillsWorker(t, store, "named-worker", nil)
	app, slot, locks := newTestApplication(store)
	failClear := false
	slot.current = &instructionFaultRuntime{apply: func(req instructionApply) (instructionResult, error) {
		if req.Clear && failClear {
			return instructionResult{File: "failed"}, nil
		}
		return instructionResult{File: "succeeded"}, nil
	}}
	apply := func(req InstructionRequest) ContainerInstruction {
		t.Helper()
		preview, err := app.InstructionPreview(ctx, "named-worker", req)
		if err != nil {
			t.Fatal(err)
		}
		req.Confirmation = preview.Confirmation
		if _, err := app.ApplyInstruction(ctx, "named-worker", req); err != nil {
			t.Fatal(err)
		}
		unlock := locks.Lock("named-worker")
		unlock()
		state, err := store.GetContainerInstruction(ctx, "named-worker", "codex")
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	profile, err := store.SaveInstruction(ctx, Instruction{ID: "named-profile", Name: "coding", Agent: "codex", Content: "rules"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"coding", "coding2"} {
		if profile.Name != name {
			profile.Name = name
			profile, err = store.SaveInstruction(ctx, profile)
			if err != nil {
				t.Fatal(err)
			}
		}
		state := apply(InstructionRequest{Agent: "codex", ConfigID: profile.ID})
		if state.Name != name || state.Snapshot != nil || state.Operation.File != "succeeded" {
			t.Fatalf("current name missing or old snapshot retained: %+v", state)
		}
	}
	if err := store.DeleteInstruction(ctx, profile.ID); err != nil {
		t.Fatal(err)
	}
	failClear = true
	if state := apply(InstructionRequest{Agent: "codex", Clear: true}); state.Name != "coding2" || state.Operation.File != "failed" {
		t.Fatalf("failed clear erased current identity: %+v", state)
	}
	failClear = false
	if state := apply(InstructionRequest{Agent: "codex", Clear: true}); state.Name != "" || state.Operation.File != "succeeded" {
		t.Fatalf("successful clear retained current identity: %+v", state)
	}
}
