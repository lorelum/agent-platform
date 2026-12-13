package skills_test

import (
	"context"
	"errors"
	"testing"
	"time"

	. "github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

func TestSkillsWaitsForOperationAndRevalidates(t *testing.T) {
	for _, outcome := range []string{"released", "changed", "cancelled"} {
		t.Run(outcome, func(t *testing.T) {
			store := openLifecycleStore(t)
			seedSkills(t, store)
			seedSkillsWorker(t, store, "waiting", nil)
			app, slot, locks := newTestApplication(store)
			runtime := &controlledSkillsRuntime{apply: func(context.Context, string, SkillsRequest) (SkillsResult, error) {
				return SkillsResult{Items: []SkillOutcome{{Directory: "demo", Action: "replace", Status: "succeeded"}}}, nil
			}}
			slot.current = runtime
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			preview, err := app.SkillsPreview(ctx, "waiting", "selected", false)
			if err != nil {
				t.Fatal(err)
			}
			unlock := locks.Lock("waiting")
			defer func() {
				if unlock != nil {
					unlock()
				}
			}()
			done := make(chan error, 1)
			go func() {
				_, err := app.InjectSkills(ctx, "waiting", "selected", preview.Confirmation, false)
				done <- err
			}()
			select {
			case err := <-done:
				t.Fatalf("request rejected instead of waiting: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			state, err := store.GetContainerSkills(context.Background(), "waiting")
			if err != nil || state.Operation != nil {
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
					if _, err := store.SaveSkillTemplate(ctx, SkillTemplate{ID: "selected", Name: "changed", Members: []string{}}, 1); err != nil {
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
			state, err = store.GetContainerSkills(context.Background(), "waiting")
			if err != nil {
				t.Fatal(err)
			}
			if outcome == "released" {
				if state.Operation == nil || state.Operation.Status != "completed" || runtime.calls != 1 {
					t.Fatalf("apply not completed exactly once: %+v calls=%d", state, runtime.calls)
				}
			} else if state.Operation != nil || runtime.calls != 0 {
				t.Fatalf("rejected request wrote: %+v calls=%d", state, runtime.calls)
			}
		})
	}
}
