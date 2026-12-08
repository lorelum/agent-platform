package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/agentrun"
	"github.com/lorelum/agent-platform/internal/apperr"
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
	restarted, err := svc.StartConversation(ctx, b, other.ConversationID, agentrun.ConversationInput{MessageID: "after-fenced-cancel", Input: "new turn"})
	if err != nil || restarted.ConversationID != other.ConversationID || restarted.RunID == other.RunID {
		t.Fatalf("fresh turn after initial fenced cancel = %+v, %v", restarted, err)
	}
	jobs, err = store.PendingAgentRuns(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].RunID != restarted.RunID || jobs[0].PreviousRunID != "" {
		t.Fatalf("fresh turn must not adopt nonexistent history: %+v, %v", jobs, err)
	}
}
