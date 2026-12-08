package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/agentrun"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/pressly/goose/v3"
)

func TestAgentConversationPlacementReplayAndFixedSnapshot(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	const owner = "conversation-owner"
	a := agentrun.Scope{Owner: owner, WorkerID: "ctr-000000000001", PodUID: "pod-accepted"}
	b := agentrun.Scope{Owner: owner, WorkerID: "ctr-000000000002", PodUID: "pod-b"}
	if _, err := store.db.Exec(`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES (?,?,'',0,1,1)`, owner, owner); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []agentrun.Scope{a, b} {
		if _, err := store.db.Exec(`INSERT INTO containers(id,name,framework,status,owner_user_id) VALUES (?,?,'omp','running',?)`, scope.WorkerID, scope.WorkerID, owner); err != nil {
			t.Fatal(err)
		}
	}
	svc := agentrun.New(store, &lostRunStart{}, slog.New(slog.DiscardHandler))
	definition := agentrun.Definition{Model: "offline/summary", SystemInstructions: "summarize v1", Tools: []string{}}
	if _, err := svc.Publish(ctx, owner, "summary", definition); err != nil {
		t.Fatal(err)
	}
	change := svc.ConversationChanges()
	input := agentrun.ConversationInput{DefinitionID: "summary", WorkspaceID: "work-original", MessageID: "draft-message", Input: "@test.txt"}
	compact := input
	compact.Input = "/compact"
	if _, err := svc.StartConversation(ctx, a, "", compact); !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("compact cannot create an empty conversation: %v", err)
	}
	first, err := svc.StartConversation(ctx, a, "", input)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-change:
	default:
		t.Fatal("committed conversation did not wake discovery")
	}
	change = svc.ConversationChanges()
	if replay, err := svc.StartConversation(ctx, a, "", input); err != nil || replay != first {
		t.Fatalf("manual retry = %+v, %v", replay, err)
	}
	changed := input
	changed.WorkspaceID = "work-changed"
	if _, err := svc.StartConversation(ctx, a, "", changed); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("changed placement = %v", err)
	}
	select {
	case <-change:
		t.Fatal("idempotent retry notified discovery")
	default:
	}
	other, err := svc.StartConversation(ctx, b, "", input)
	if err != nil || other == first {
		t.Fatalf("separate Worker start = %+v, %v", other, err)
	}
	otherJob := agentrun.Job{Owner: owner, Run: agentrun.Run{Receipt: other, DefinitionID: "summary", Status: agentrun.Accepted}}
	otherVersion, bound, err := store.BindAgentRun(ctx, otherJob, b.PodUID)
	if err != nil || !bound {
		t.Fatalf("bind initial cancellation fixture: %t, %v", bound, err)
	}
	otherJob.Status, otherJob.Revision = agentrun.Dispatching, otherVersion.Revision
	if err := store.RecordAgentRun(ctx, otherJob, agentrun.Cancelled, "", wire.CancelledBeforePrompt); err != nil {
		t.Fatal(err)
	}
	listed, err := svc.Conversations(ctx, a)
	if err != nil || len(listed) != 1 || listed[0].ConversationID != first.ConversationID || listed[0].WorkspaceID != input.WorkspaceID {
		t.Fatalf("manual placement = %+v, %v", listed, err)
	}
	if _, err := svc.Snapshot(ctx, b, first.ConversationID); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("cross-Worker snapshot = %v", err)
	}
	if err := svc.Control(ctx, b, first.RunID, wire.Control{ConversationID: first.ConversationID, Action: "cancel", MessageID: "stop"}); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("cross-Worker cancel = %v", err)
	}
	follow := agentrun.ConversationInput{MessageID: "follow-up", Input: "again"}
	if _, err := svc.StartConversation(ctx, a, first.ConversationID, follow); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("second active Run = %v", err)
	}
	definition.SystemInstructions = "summarize v2"
	if _, err := svc.Publish(ctx, owner, "summary", definition); err != nil {
		t.Fatal(err)
	}
	jobs, err := store.PendingAgentRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var job agentrun.Job
	for _, candidate := range jobs {
		if candidate.RunID == first.RunID {
			job = candidate
			break
		}
	}
	v, bound, err := store.BindAgentRun(ctx, job, a.PodUID)
	if err != nil || !bound || v.Revision != 2 || job.PodUID != a.PodUID {
		t.Fatalf("Run binding = %+v, %v, %v, generation=%q", v, bound, err, job.PodUID)
	}
	job.Status, job.Revision = agentrun.Dispatching, v.Revision
	// JSON escaping makes each valid item > 750 KiB. A count-only limit
	// would emit both over the byte budget and skip the frozen backfill path.
	text := strings.Repeat("\x01", wire.MaxReport)
	firstBatch := []wire.Event{{RunID: job.RunID, Type: "assistant", ID: "item-a", Text: &text}, {RunID: job.RunID, Type: "assistant", ID: "item-b", Text: &text}}
	if err := store.RecordRunObservation(ctx, job, agentrun.Running, "", "", firstBatch); err != nil {
		t.Fatal(err)
	}
	snap, err := svc.Snapshot(ctx, a, first.ConversationID)
	if err != nil || snap.ActiveRunID != first.RunID || snap.Runs[0].Revision != 2 || snap.Cursor >= snap.SnapshotCursor {
		t.Fatalf("expected a paged active snapshot, cursor %d/%d, err=%v", snap.Cursor, snap.SnapshotCursor, err)
	}
	job.Status, job.WorkerCursor = agentrun.Running, 2
	small := "final item"
	if err := store.RecordRunObservation(ctx, job, agentrun.Succeeded, small, "", []wire.Event{{RunID: job.RunID, Type: "assistant", ID: "item-b", Text: &small}}); err != nil {
		t.Fatal(err)
	}
	page, err := svc.Events(ctx, a, first.ConversationID, snap.Cursor, &snap.SnapshotCursor)
	if err != nil || page.Cursor != snap.SnapshotCursor {
		t.Fatalf("fixed backfill cursor = %d, want %d, %v", page.Cursor, snap.SnapshotCursor, err)
	}
	live, err := svc.Events(ctx, a, first.ConversationID, page.Cursor, nil)
	if err != nil || len(live.Events) != 2 || live.Cursor != snap.SnapshotCursor+2 {
		t.Fatalf("live continuation cursor = %d, events=%d, %v", live.Cursor, len(live.Events), err)
	}
	var last wire.Event
	if err := json.Unmarshal(live.Events[1], &last); err != nil || last.Status != agentrun.Succeeded || last.Revision != 2 {
		t.Fatalf("live Run status = %+v, %v", last, err)
	}
	if _, err := svc.Events(ctx, a, first.ConversationID, live.Cursor+1, nil); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("cursor beyond high-water = %v", err)
	}
	second, err := svc.StartConversation(ctx, a, first.ConversationID, follow)
	if err != nil || second.ConversationID != first.ConversationID || second.RunID == first.RunID {
		t.Fatalf("continuation = %+v, %v", second, err)
	}
	disabled := agentrun.New(store, nil, slog.New(slog.DiscardHandler))
	if replay, err := disabled.StartConversation(ctx, a, first.ConversationID, follow); err != nil || replay != second {
		t.Fatalf("continuation retry with dispatch paused = %+v, %v", replay, err)
	}
	// An accepted attempt can fail before binding when its Pod is replaced.
	// Keep its receipt and failure while resuming the last proven SDK history.
	r2 := agentrun.Job{Run: agentrun.Run{Receipt: second, Status: agentrun.Accepted}}
	if err := store.RecordAgentRun(ctx, r2, agentrun.Failed, "", "worker_unavailable_before_start"); err != nil {
		t.Fatal(err)
	}
	secondView, err := svc.Get(ctx, owner, second.RunID)
	if err != nil || secondView.Status != agentrun.Failed || secondView.Revision != 0 {
		t.Fatalf("failed R2 = %+v, %v", secondView, err)
	}
	latest, err := svc.Snapshot(ctx, a, first.ConversationID)
	if err != nil || len(latest.Runs) != 1 || latest.Runs[0].RunID != second.RunID {
		t.Fatalf("latest attempt = %+v, %v", latest.Runs, err)
	}
	capacityInput := agentrun.ConversationInput{MessageID: "at-capacity", Input: "try while the Worker is full"}
	capacityAttempt, err := svc.StartConversation(ctx, a, first.ConversationID, capacityInput)
	if err != nil {
		t.Fatal(err)
	}
	jobs, err = store.PendingAgentRuns(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].RunID != capacityAttempt.RunID {
		t.Fatalf("pending capacity attempt = %+v, %v", jobs, err)
	}
	version, bound, err := store.BindAgentRun(ctx, jobs[0], a.PodUID)
	if err != nil || !bound {
		t.Fatalf("capacity attempt binding = %v, %v", bound, err)
	}
	rejected := jobs[0]
	rejected.Status, rejected.Revision = agentrun.Dispatching, version.Revision
	if err := store.RecordAgentRun(ctx, rejected, agentrun.Failed, "", agentrun.FailureStartUnclaimed); err != nil {
		t.Fatal(err)
	}
	if replay, err := svc.StartConversation(ctx, a, first.ConversationID, capacityInput); err != nil || replay != capacityAttempt {
		t.Fatalf("capacity attempt replay = %+v, %v", replay, err)
	}
	for _, scenario := range []struct {
		name, status, failure string
		bind                  bool
	}{
		{"release-before-binding", agentrun.Cancelled, "release", false},
		{"drain-before-claim", agentrun.Cancelled, "release_before_claim", true},
		{"cancel-before-prompt", agentrun.Cancelled, wire.CancelledBeforePrompt, true},
		{"report-capability-missing", agentrun.Failed, "worker_save_report_unavailable", true},
	} {
		msg := agentrun.ConversationInput{MessageID: scenario.name, Input: "try with original history"}
		receipt, err := svc.StartConversation(ctx, a, first.ConversationID, msg)
		if err != nil || receipt.ConversationID != first.ConversationID {
			t.Fatalf("%s continuation: %+v %v", scenario.name, receipt, err)
		}
		jobs, err = store.PendingAgentRuns(ctx)
		if err != nil || len(jobs) != 1 || jobs[0].RunID != receipt.RunID || jobs[0].PreviousRunID != first.RunID {
			t.Fatalf("%s predecessor: %+v %v", scenario.name, jobs, err)
		}
		job := jobs[0]
		if scenario.bind {
			v, bound, err := store.BindAgentRun(ctx, job, a.PodUID)
			if err != nil || !bound {
				t.Fatalf("%s binding: %t %v", scenario.name, bound, err)
			}
			job.Status, job.Revision = agentrun.Dispatching, v.Revision
		}
		if err := store.RecordAgentRun(ctx, job, scenario.status, "", scenario.failure); err != nil {
			t.Fatal(err)
		}
		if replay, err := svc.StartConversation(ctx, a, first.ConversationID, msg); err != nil || replay != receipt {
			t.Fatalf("%s replay: %+v %v", scenario.name, replay, err)
		}
	}
	dispatch := &lostRunStart{started: make(chan wire.Manifest, 1), mayComplete: make(chan struct{})}
	svc = agentrun.New(store, dispatch, slog.New(slog.DiscardHandler))
	third, err := svc.StartConversation(ctx, a, first.ConversationID, agentrun.ConversationInput{MessageID: "third", Input: "resume the original history"})
	if err != nil || third.ConversationID != first.ConversationID {
		t.Fatalf("R3 continuation = %+v, %v", third, err)
	}
	runCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); svc.Serve(runCtx) }()
	defer func() { stop(); <-done }()
	select {
	case manifest := <-dispatch.started:
		if manifest.RunID != third.RunID || manifest.PreviousRunID != first.RunID || dispatch.calls.Load() != 1 {
			t.Fatalf("dispatch after pre-bind failure = %+v, starts=%d", manifest, dispatch.calls.Load())
		}
	case <-runCtx.Done():
		t.Fatal("R3 did not dispatch")
	}
	if replay, err := svc.StartConversation(ctx, a, first.ConversationID, follow); err != nil || replay != second {
		t.Fatalf("failed R2 replay = %+v, %v", replay, err)
	}
	stop()
	<-done
	jobs, err = store.PendingAgentRuns(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].RunID != third.RunID {
		t.Fatalf("pending after R3 dispatch = %+v, %v", jobs, err)
	}
	if err := store.RecordAgentRun(ctx, jobs[0], agentrun.Failed, "", "worker_rejected_start"); err != nil {
		t.Fatal(err)
	}
	fourth, err := svc.StartConversation(ctx, a, first.ConversationID, agentrun.ConversationInput{MessageID: "fourth", Input: "try the current history"})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err = store.PendingAgentRuns(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].RunID != fourth.RunID || jobs[0].PreviousRunID != third.RunID {
		t.Fatalf("a bound failure must remain the history predecessor: %+v, %v", jobs, err)
	}
	if err := store.RecordAgentRun(ctx, jobs[0], agentrun.Unknown, "", "fixture_unknown"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.StartConversation(ctx, a, first.ConversationID, agentrun.ConversationInput{MessageID: "fifth", Input: "try again"}); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("continuation across unknown attempt = %v", err)
	}
	compact = agentrun.ConversationInput{MessageID: "compact-empty", Input: "/compact"}
	if _, err := svc.StartConversation(ctx, b, other.ConversationID, compact); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("compact after fenced initial cancellation must not create a first turn: %v", err)
	}
	restarted, err := svc.StartConversation(ctx, b, other.ConversationID, agentrun.ConversationInput{MessageID: "after-fenced-cancel", Input: "new turn"})
	if err != nil || restarted.ConversationID != other.ConversationID || restarted.RunID == other.RunID {
		t.Fatalf("fresh turn after initial fenced cancel = %+v, %v", restarted, err)
	}
	jobs, err = store.PendingAgentRuns(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].RunID != restarted.RunID || jobs[0].PreviousRunID != "" {
		t.Fatalf("fresh turn must not adopt nonexistent history: %+v, %v", jobs, err)
	}
}

func TestAgentRunCancelReceiptFencesStaleMissingClaim(t *testing.T) {
	for _, tc := range []struct {
		name, failure string
	}{
		{"legacy-replay", agentrun.FailureClaimUnconfirmed},
		{"missing-before-receipt", agentrun.FailureClaimUnconfirmed},
		{"missing-after-receipt", agentrun.FailureClaimUnconfirmed},
		{"cancelled-before-receipt", ""},
		{"fresh-missing-after-receipt", agentrun.FailureClaimUnconfirmed},
		{"timeout-before-receipt", agentrun.FailureObservationUnavailable},
		{"timeout-after-receipt", agentrun.FailureObservationUnavailable},
		{"fresh-timeout-after-receipt", agentrun.FailureObservationUnavailable},
	} {
		order := tc.name
		t.Run(order, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "agent-runs.db")
			var store *Store
			if order == "legacy-replay" {
				legacy, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = legacy.Close() })
				goose.SetBaseFS(migrationsFS)
				if err := goose.SetDialect("sqlite"); err != nil {
					t.Fatal(err)
				}
				if err := goose.UpTo(legacy, "migrations", 42); err != nil {
					t.Fatal(err)
				}
				store = &Store{db: legacy}
			} else {
				var err error
				store, err = Open(ctx, path)
				if err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() { _ = store.Close() })
			scope := agentrun.Scope{Owner: "cancel-owner", WorkerID: "ctr-000000000001", PodUID: "pod-accepted"}
			if _, err := store.db.Exec(`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES (?,?,'',0,1,1)`, scope.Owner, scope.Owner); err != nil {
				t.Fatal(err)
			}
			if _, err := store.db.Exec(`INSERT INTO containers(id,name,framework,status,owner_user_id) VALUES (?,?,'omp','running',?)`, scope.WorkerID, scope.WorkerID, scope.Owner); err != nil {
				t.Fatal(err)
			}
			svc := agentrun.New(store, &lostRunStart{}, slog.New(slog.DiscardHandler))
			if _, err := svc.Publish(ctx, scope.Owner, "summary", agentrun.Definition{Model: "offline/summary", SystemInstructions: "summarize", Tools: []string{}}); err != nil {
				t.Fatal(err)
			}
			first, err := svc.StartConversation(ctx, scope, "", agentrun.ConversationInput{
				DefinitionID: "summary", WorkspaceID: "work", MessageID: order, Input: "first turn",
			})
			if err != nil {
				t.Fatal(err)
			}
			job := agentrun.Job{Owner: scope.Owner, Run: agentrun.Run{Receipt: first, DefinitionID: "summary", Status: agentrun.Accepted}}
			v, bound, err := store.BindAgentRun(ctx, job, scope.PodUID)
			if err != nil || !bound {
				t.Fatalf("bind: %t, %v", bound, err)
			}
			job.Status, job.Revision, job.PodUID = agentrun.Dispatching, v.Revision, scope.PodUID
			control := wire.Control{ConversationID: first.ConversationID, Action: "cancel", MessageID: "stop"}
			if order == "legacy-replay" {
				if _, err := store.db.Exec(`UPDATE agent_runs SET status='unknown',failure=? WHERE id=?`, tc.failure, first.RunID); err != nil {
					t.Fatal(err)
				}
				if _, err := store.db.Exec(`INSERT INTO agent_run_controls(run_id,message_id,fingerprint) VALUES (?,?,?)`, first.RunID, control.MessageID, agentrun.ControlFingerprint(control)); err != nil {
					t.Fatal(err)
				}
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				upgraded, err := Open(ctx, path)
				if err != nil {
					t.Fatal(err)
				}
				store.db = upgraded.db
				// No Worker implements Control in this fixture: the old receipt
				// must recover the state without trying to redeliver the cancel.
				if err := svc.Control(ctx, scope, first.RunID, control); err != nil {
					t.Fatal(err)
				}
			}
			recordUnknown := func(j agentrun.Job) {
				t.Helper()
				if err := store.RecordAgentRun(ctx, j, agentrun.Unknown, "", tc.failure); err != nil {
					t.Fatal(err)
				}
			}
			wantPrevious := ""
			if order == "cancelled-before-receipt" {
				wantPrevious = first.RunID
			}
			pending := func() []agentrun.Job {
				t.Helper()
				jobs, err := store.PendingAgentRuns(ctx)
				if err != nil {
					t.Fatal(err)
				}
				return jobs
			}
			if order == "missing-before-receipt" || order == "timeout-before-receipt" {
				recordUnknown(job)
			} else if order == "cancelled-before-receipt" {
				if err := store.RecordAgentRun(ctx, job, agentrun.Cancelled, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.RecordConversationControl(ctx, job, control); err != nil {
				t.Fatal(err)
			}
			if _, replay, err := store.ConversationControl(ctx, scope, first.RunID, control); err != nil || !replay {
				t.Fatalf("cancel receipt replay = %t, %v", replay, err)
			}
			if order == "missing-after-receipt" || order == "timeout-after-receipt" {
				recordUnknown(job) // this observation started before the receipt committed
			}
			jobs := pending()
			if order == "cancelled-before-receipt" {
				if len(jobs) != 0 {
					t.Fatalf("cancel receipt reopened a terminal Run: %+v", jobs)
				}
			} else {
				if len(jobs) != 1 || jobs[0].RunID != first.RunID || jobs[0].Status != agentrun.Dispatching || jobs[0].PodUID != scope.PodUID || jobs[0].ContentID != v.ContentID {
					t.Fatalf("must observe the original binding without Start: %+v", jobs)
				}
				if order == "fresh-missing-after-receipt" || order == "fresh-timeout-after-receipt" {
					recordUnknown(jobs[0])
					if err := store.RecordConversationControl(ctx, job, control); err != nil {
						t.Fatal(err)
					}
					if run, err := svc.Get(ctx, scope.Owner, first.RunID); err != nil || run.Status != agentrun.Unknown || run.Failure != tc.failure {
						t.Fatalf("fresh observation timeout = %+v, %v", run, err)
					}
					return
				}
				if err := store.RecordAgentRun(ctx, jobs[0], agentrun.Cancelled, "", wire.CancelledBeforePrompt); err != nil {
					t.Fatal(err)
				}
			}
			next, err := svc.StartConversation(ctx, scope, first.ConversationID, agentrun.ConversationInput{MessageID: "resume", Input: "continue here"})
			if err != nil || next.ConversationID != first.ConversationID || next.RunID == first.RunID {
				t.Fatalf("continue after observed cancel = %+v, %v", next, err)
			}
			jobs = pending()
			if len(jobs) != 1 || jobs[0].RunID != next.RunID || jobs[0].PreviousRunID != wantPrevious {
				t.Fatalf("continuation predecessor must reflect the observed cancel outcome: %+v", jobs)
			}
			if err := store.RecordAgentRun(ctx, jobs[0], agentrun.Failed, "", "worker_unavailable_before_start"); err != nil {
				t.Fatal(err)
			}
		})
	}
}
