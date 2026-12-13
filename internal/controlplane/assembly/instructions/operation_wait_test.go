package instructions_test

import (
	"context"
	"errors"
	"testing"
	"time"

	. "github.com/lorelum/agent-platform/internal/controlplane/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

func TestInstructionWaitsForOperationAndRevalidates(t *testing.T) {
	for _, outcome := range []string{"released", "changed", "cancelled"} {
		t.Run(outcome, func(t *testing.T) {
			store := openLifecycleStore(t)
			seedSkillsWorker(t, store, "waiting", nil)
			app, slot, locks := newTestApplication(store)
			runtime := &instructionFaultRuntime{apply: func(instructionApply) (instructionResult, error) { return instructionResult{File: "succeeded"}, nil }}
			slot.current = runtime
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := InstructionRequest{Agent: "codex", Clear: true}
			preview, err := app.InstructionPreview(ctx, "waiting", req)
			if err != nil {
				t.Fatal(err)
			}
			req.Confirmation = preview.Confirmation
			unlock := locks.Lock("waiting")
			defer func() {
				if unlock != nil {
					unlock()
				}
			}()
			done := make(chan error, 1)
			go func() { _, err := app.ApplyInstruction(ctx, "waiting", req); done <- err }()
			select {
			case err := <-done:
				t.Fatalf("request rejected instead of waiting: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			// No accepted state or worker write while the resource operation owns the lock.
			state, err := store.GetContainerInstruction(context.Background(), "waiting", "codex")
			if err != nil || state.Revision != 0 {
				t.Fatalf("accepted while waiting: %+v %v", state, err)
			}
			if outcome == "cancelled" {
				cancel()
				select {
				case err := <-done:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("cancel: %v", err)
					}
				case <-time.After(time.Second):
					t.Fatal("cancel did not stop wait")
				}
			} else {
				if outcome == "changed" {
					if _, err := store.SetDesiredConfigIfRevision(ctx, "waiting", 0, []byte(`{"changed":true}`)); err != nil {
						t.Fatal(err)
					}
				}
				unlock()
				unlock = nil
				select {
				case err := <-done:
					if outcome == "released" && err != nil {
						t.Fatalf("unchanged confirmation rejected: %v", err)
					}
					if outcome == "changed" && !errors.Is(err, apperr.ErrConflict) {
						t.Fatalf("stale confirmation accepted: %v", err)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("request did not resume")
				}
			}
			if unlock != nil {
				unlock()
				unlock = nil
			}
			barrier := locks.Lock("waiting")
			barrier()
			state, err = store.GetContainerInstruction(context.Background(), "waiting", "codex")
			if err != nil {
				t.Fatal(err)
			}
			if outcome == "released" {
				if state.Operation.Status != "completed" || runtime.calls != 1 {
					t.Fatalf("apply not completed exactly once: %+v calls=%d", state, runtime.calls)
				}
			} else if state.Revision != 0 || runtime.calls != 0 {
				t.Fatalf("rejected request wrote: %+v calls=%d", state, runtime.calls)
			}
		})
	}
}
