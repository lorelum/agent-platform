package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	modernsqlite "modernc.org/sqlite"
)

// Each case holds a real writer on B while A attempts admission. No resource
// operation lock can serialize these distinct instances for the database.
func TestAssemblyAcceptanceWaitsAndRevalidates(t *testing.T) {
	for _, kind := range []string{"skills", "instructions"} {
		for _, outcome := range []string{"released", "cancelled", "deadline", "content-changed", "environment-changed", "status-changed", "scope-changed", "write-failed", "transaction-ended"} {
			t.Run(kind+"/"+outcome, func(t *testing.T) {
				ctx := context.Background()
				store := openTestStore(t)
				for _, id := range []string{"accept-a", "accept-b"} {
					if _, err := store.db.ExecContext(ctx, `INSERT INTO containers(id,name,framework,status) VALUES(?,?,?,?)`, id, id, "codex", "running"); err != nil {
						t.Fatal(err)
					}
				}
				profile, err := store.SaveInstruction(ctx, instructions.Instruction{ID: "accept-profile", Name: "Profile", Agent: "codex", Content: "confirmed"})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.SaveSkillTemplate(ctx, skills.SkillTemplate{ID: "accept-template", Name: "Template", Members: []string{}}, 0); err != nil {
					t.Fatal(err)
				}
				snapshot, err := skills.New(store).Resolve(ctx, "accept-template")
				if err != nil {
					t.Fatal(err)
				}
				if outcome == "write-failed" || outcome == "transaction-ended" {
					table := "container_skills"
					if kind == "instructions" {
						table = "container_instructions"
					}
					action := "FAIL"
					if outcome == "transaction-ended" {
						action = "ROLLBACK"
					}
					if _, err := store.db.ExecContext(ctx, `CREATE TRIGGER reject_admission AFTER INSERT ON `+table+` WHEN NEW.container_id='accept-a' BEGIN UPDATE containers SET updated_at='trigger-dirty' WHERE id='accept-b'; SELECT RAISE(`+action+`,'injected write failure'); END`); err != nil {
						t.Fatal(err)
					}
				}
				accept := func(ctx context.Context) error {
					if kind == "skills" {
						return store.AcceptContainerSkills(ctx, "accept-a", 0, 0, snapshot, skills.ContainerSkills{Directories: []string{}, Operation: &skills.SkillOperation{ID: "accepted-a", Status: "accepted"}})
					}
					return store.AcceptInstruction(ctx, "accept-a", instructions.ContainerInstruction{Agent: "codex", Snapshot: &profile, Operation: instructions.InstructionOperation{ID: "accepted-a", Status: "accepted"}}, 0)
				}
				writer, err := store.db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer writer.Rollback()
				if _, err := writer.ExecContext(ctx, `UPDATE containers SET updated_at='writer-b' WHERE id='accept-b'`); err != nil {
					t.Fatal(err)
				}
				request, cancel := context.WithCancel(ctx)
				defer cancel()
				if outcome == "deadline" {
					request, cancel = context.WithTimeout(ctx, 150*time.Millisecond)
					defer cancel()
				}
				done := make(chan error, 1)
				go func() { done <- accept(request) }()
				select {
				case err := <-done:
					t.Fatalf("admission failed instead of waiting for B writer: %v", err)
				case <-time.After(40 * time.Millisecond):
				}
				if outcome == "cancelled" || outcome == "deadline" {
					if outcome == "cancelled" {
						cancel()
					}
					select {
					case err := <-done:
						expected := context.Canceled
						if outcome == "deadline" {
							expected = context.DeadlineExceeded
						}
						if !errors.Is(err, expected) || !errors.Is(err, apperr.ErrOperationBusy) {
							t.Fatalf("cancel before admission was not a definite rejection: %v", err)
						}
					case <-time.After(time.Second):
						t.Fatal("cancelled admission did not stop while B remained locked")
					}
				} else {
					switch outcome {
					case "content-changed":
						query := `UPDATE skill_templates SET revision=revision+1 WHERE id='accept-template'`
						if kind == "instructions" {
							query = `UPDATE instructions SET revision=revision+1,content='changed' WHERE id='accept-profile'`
						}
						if _, err := writer.ExecContext(ctx, query); err != nil {
							t.Fatal(err)
						}
					case "environment-changed":
						if _, err := writer.ExecContext(ctx, `UPDATE containers SET desired_revision=desired_revision+1 WHERE id='accept-a'`); err != nil {
							t.Fatal(err)
						}
					case "status-changed":
						if _, err := writer.ExecContext(ctx, `UPDATE containers SET status='released' WHERE id='accept-a'`); err != nil {
							t.Fatal(err)
						}
					case "scope-changed":
						if kind == "skills" {
							err = saveContainerSkills(ctx, writer, "accept-a", skills.ContainerSkills{Revision: 1, Directories: []string{"existing"}})
						} else {
							err = saveContainerInstruction(ctx, writer, "accept-a", instructions.ContainerInstruction{Agent: "codex", Revision: 1})
						}
						if err != nil {
							t.Fatal(err)
						}
					}
					if err := writer.Commit(); err != nil {
						t.Fatal(err)
					}
					select {
					case err := <-done:
						if outcome == "released" && err != nil {
							t.Fatalf("unchanged confirmation rejected: %v", err)
						}
						if outcome == "write-failed" || outcome == "transaction-ended" {
							if err == nil {
								t.Fatal("injected failure committed admission")
							}
						} else if outcome != "released" && !errors.Is(err, apperr.ErrConflict) {
							t.Fatalf("stale confirmation accepted: %v", err)
						}
					case <-time.After(2 * time.Second):
						t.Fatal("admission did not resume after writer release")
					}
				}
				if err := writer.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
					t.Fatal(err)
				}
				revision := int64(0)
				operation := ""
				if kind == "skills" {
					state, e := store.GetContainerSkills(ctx, "accept-a")
					err = e
					revision = state.Revision
					if state.Operation != nil {
						operation = state.Operation.ID
					}
				} else {
					state, e := store.GetContainerInstruction(ctx, "accept-a", "codex")
					err = e
					revision = state.Revision
					operation = state.Operation.ID
				}
				if err != nil {
					t.Fatal(err)
				}
				if outcome == "released" {
					if revision != 1 || operation != "accepted-a" {
						t.Fatalf("missing accepted state revision=%d op=%s", revision, operation)
					}
				} else {
					expected := int64(0)
					if outcome == "scope-changed" {
						expected = 1
					}
					if revision != expected || operation != "" {
						t.Fatalf("rejected admission changed state revision=%d op=%s", revision, operation)
					}
				}
				if outcome == "write-failed" || outcome == "transaction-ended" {
					var updated string
					if err := store.db.QueryRowContext(ctx, `SELECT updated_at FROM containers WHERE id='accept-b'`).Scan(&updated); err != nil {
						t.Fatal(err)
					}
					if updated != "writer-b" {
						t.Fatalf("failed transaction retained trigger write: %s", updated)
					}
				}
				// Drain the pool down to one returned connection, then perform another
				// write transaction. A leaked manual transaction cannot survive this probe.
				store.db.SetMaxOpenConns(1)
				verifyCtx, stop := context.WithTimeout(ctx, time.Second)
				defer stop()
				var busyTimeout int
				if err := store.db.QueryRowContext(verifyCtx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil || busyTimeout != 5000 {
					t.Fatalf("connection setting leaked: busy_timeout=%d err=%v", busyTimeout, err)
				}
				tx, err := store.db.BeginTx(verifyCtx, nil)
				if err != nil {
					t.Fatalf("connection was not returned cleanly: %v", err)
				}
				if _, err := tx.ExecContext(verifyCtx, `UPDATE containers SET updated_at='after-cleanup' WHERE id='accept-b'`); err != nil {
					tx.Rollback()
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestImmediateCancellationAfterConnectionIsReservationBusy(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	drv := &modernsqlite.Driver{}
	drv.RegisterConnectionHook(func(modernsqlite.ExecQuerierContext, string) error {
		cancel()
		return nil
	})
	name := t.TempDir()
	sql.Register(name, drv)
	db, err := sql.Open(name, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := &Store{db: db}
	called := false
	err = store.withImmediateTx(ctx, func(queryer) error {
		called = true
		return nil
	})
	if called || !errors.Is(err, context.Canceled) || !errors.Is(err, errImmediateBusy) {
		t.Fatalf("pre-admission cancellation was not a definite rejection: callback=%t err=%v", called, err)
	}
}

func TestImmediateTransactionCancellationRollsBackWrites(t *testing.T) {
	store := openTestStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := store.withImmediateTx(ctx, func(q queryer) error {
		if _, err := q.ExecContext(ctx, `INSERT INTO containers(id,name,framework,status) VALUES('cancelled-write','cancelled-write','codex','running')`); err != nil {
			return err
		}
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || errors.Is(err, errImmediateBusy) {
		t.Fatalf("cancelled write committed: %v", err)
	}
	var count int
	if err := store.db.QueryRowContext(context.Background(), `SELECT count(*) FROM containers WHERE id='cancelled-write'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("cancelled transaction retained write: count=%d err=%v", count, err)
	}
	if err := store.withImmediateTx(context.Background(), func(q queryer) error {
		_, err := q.ExecContext(context.Background(), `INSERT INTO containers(id,name,framework,status) VALUES('next-write','next-write','codex','running')`)
		return err
	}); err != nil {
		t.Fatalf("cancelled transaction retained writer lock: %v", err)
	}
}

func TestImmediateCommitFailureIsNotReservationBusy(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	if _, err := store.db.ExecContext(ctx, `CREATE TABLE commit_guard(owner TEXT REFERENCES containers(id) DEFERRABLE INITIALLY DEFERRED)`); err != nil {
		t.Fatal(err)
	}
	err := store.withImmediateTx(ctx, func(q queryer) error {
		if _, err := q.ExecContext(ctx, `INSERT INTO containers(id,name,framework,status) VALUES('commit-failed','commit-failed','codex','running')`); err != nil {
			return err
		}
		_, err := q.ExecContext(ctx, `INSERT INTO commit_guard(owner) VALUES('missing-owner')`)
		return err
	})
	if err == nil || errors.Is(err, errImmediateBusy) || errors.Is(err, apperr.ErrOperationBusy) {
		t.Fatalf("commit failure presented as safe admission retry: %v", err)
	}
	var count int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM containers WHERE id='commit-failed'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("failed commit retained admission: count=%d err=%v", count, err)
	}
	if err := store.withImmediateTx(ctx, func(q queryer) error {
		_, err := q.ExecContext(ctx, `INSERT INTO containers(id,name,framework,status) VALUES('after-failed-commit','after-failed-commit','codex','running')`)
		return err
	}); err != nil {
		t.Fatalf("failed commit retained transaction: %v", err)
	}
}
