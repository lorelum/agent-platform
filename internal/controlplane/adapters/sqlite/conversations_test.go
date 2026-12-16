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
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
	"github.com/pressly/goose/v3"
)

func TestAgentConversationPlacementReplayAndFixedSnapshot(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	const owner = "conversation-owner"
	caps := agentrun.RunCapabilities{CustomRuntimeVersion: customruntime.Version}
	a := agentrun.Scope{Owner: owner, WorkerID: "ctr-000000000001", PodUID: "pod-accepted", RunCapabilities: caps}
	b := agentrun.Scope{Owner: owner, WorkerID: "ctr-000000000002", PodUID: "pod-b", RunCapabilities: caps}
	if _, err := store.db.Exec(`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES (?,?,'',0,1,1)`, owner, owner); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []agentrun.Scope{a, b} {
		if _, err := store.db.Exec(`INSERT INTO containers(id,name,framework,status,owner_user_id,custom_enabled) VALUES (?,?,'omp','running',?,1)`, scope.WorkerID, scope.WorkerID, owner); err != nil {
			t.Fatal(err)
		}
	}
	svc := agentrun.New(store, &lostRunStart{}, slog.New(slog.DiscardHandler))
	profile := agentrun.ProfileContent{Name: "Summary", Model: "offline/summary", SystemInstructions: "summarize v1"}
	if _, err := store.CreateProfile(ctx, owner, "summary", "", profile); err != nil {
		t.Fatal(err)
	}
	assignTestProfile(t, store, owner, a.WorkerID, "summary")
	assignTestProfile(t, store, owner, b.WorkerID, "summary")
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
	profile.SystemInstructions = "summarize v2"
	if _, err := store.PublishProfile(ctx, owner, "summary", 1, profile); err != nil {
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
	if committed, err := store.RecordRunObservation(ctx, job, agentrun.Running, "", "", firstBatch); err != nil || !committed {
		t.Fatal(err)
	}
	if committed, err := store.RecordRunObservation(ctx, job, agentrun.Running, "", "", firstBatch); err != nil || committed {
		t.Fatalf("stale cursor accepted: committed=%v err=%v", committed, err)
	}
	snap, err := svc.Snapshot(ctx, a, first.ConversationID)
	if err != nil || snap.ActiveRunID != first.RunID || snap.Runs[0].Revision != 2 || snap.Cursor >= snap.SnapshotCursor {
		t.Fatalf("expected a paged active snapshot, cursor %d/%d, err=%v", snap.Cursor, snap.SnapshotCursor, err)
	}
	job.Status, job.WorkerCursor = agentrun.Running, 2
	small := "final item"
	if committed, err := store.RecordRunObservation(ctx, job, agentrun.Succeeded, small, "", []wire.Event{{RunID: job.RunID, Type: "assistant", ID: "item-b", Text: &small}}); err != nil || !committed {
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
		{"stdio-mcp-before-prompt", agentrun.Failed, wire.UnsupportedTransport, true},
		{"custom-runtime-version-mismatch", agentrun.Failed, agentrun.FailureCustomRuntimeUnavailable, true},
		{"thinking-capability-missing", agentrun.Failed, agentrun.FailureThinkingLevelUnavailable, true},
		{"thinking-level-unsupported", agentrun.Failed, wire.ThinkingLevelUnsupported, true},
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
		var after int64
		if scenario.failure == wire.UnsupportedTransport {
			snapshot, err := svc.Snapshot(ctx, a, first.ConversationID)
			if err != nil {
				t.Fatal(err)
			}
			after = snapshot.SnapshotCursor
		}
		if err := store.RecordAgentRun(ctx, job, scenario.status, "", scenario.failure); err != nil {
			t.Fatal(err)
		}
		if scenario.failure == wire.UnsupportedTransport {
			page, err := svc.Events(ctx, a, first.ConversationID, after, nil)
			if err != nil {
				t.Fatal(err)
			}
			var terminal wire.Event
			if len(page.Events) == 0 || json.Unmarshal(page.Events[len(page.Events)-1], &terminal) != nil ||
				terminal.RunID != receipt.RunID || terminal.Status != agentrun.Failed ||
				terminal.Text == nil || *terminal.Text != wire.UnsupportedTransport {
				t.Fatalf("terminal command error missing from conversation replay: %+v", terminal)
			}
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
	mcpJob := jobs[0]
	boundVersion, bound, err := store.BindAgentRun(ctx, mcpJob, a.PodUID)
	if err != nil || !bound {
		t.Fatalf("bind MCP Run: %t, %v", bound, err)
	}
	mcpJob.Status, mcpJob.Revision = agentrun.Dispatching, boundVersion.Revision
	beforeMCP, err := svc.Snapshot(ctx, a, first.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	completed := wire.Event{Seq: 1, RunID: fourth.RunID, Type: "tool", ID: "lookup-call", Status: "completed"}
	if committed, err := store.RecordRunObservation(ctx, mcpJob, agentrun.Unknown, "", wire.MCPSummaryUnavailable, []wire.Event{completed}); err != nil || !committed {
		t.Fatal(err)
	}
	mcpPage, err := svc.Events(ctx, a, first.ConversationID, beforeMCP.SnapshotCursor, nil)
	if err != nil {
		t.Fatal(err)
	}
	var tool, terminal wire.Event
	if len(mcpPage.Events) != 2 || json.Unmarshal(mcpPage.Events[0], &tool) != nil || json.Unmarshal(mcpPage.Events[1], &terminal) != nil ||
		tool.ID != completed.ID || tool.Status != completed.Status || terminal.RunID != fourth.RunID ||
		terminal.Status != agentrun.Unknown || terminal.Text == nil || *terminal.Text != wire.MCPSummaryUnavailable {
		t.Fatalf("completed MCP event and unavailable summary not replayable: tool=%+v terminal=%+v", tool, terminal)
	}
	if _, err := svc.StartConversation(ctx, a, first.ConversationID, agentrun.ConversationInput{MessageID: "fifth", Input: "try again"}); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("continuation across unknown attempt = %v", err)
	}
	compact = agentrun.ConversationInput{MessageID: "compact-empty", Input: "/compact"}
	if _, err := svc.StartConversation(ctx, b, other.ConversationID, compact); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("compact after fenced initial cancellation must not create a first turn: %v", err)
	}
	turn := agentrun.ConversationInput{MessageID: "after-fenced-cancel", Input: "new turn"}
	restarted, err := svc.StartConversation(ctx, b, other.ConversationID, turn)
	if err != nil || restarted.ConversationID != other.ConversationID || restarted.RunID == other.RunID {
		t.Fatalf("fresh turn after initial fenced cancel = %+v, %v", restarted, err)
	}
	jobs, err = store.PendingAgentRuns(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].RunID != restarted.RunID || jobs[0].PreviousRunID != "" {
		t.Fatalf("fresh turn must not adopt nonexistent history: %+v, %v", jobs, err)
	}
	if err := store.SetProfileAssignment(ctx, owner, b.WorkerID, "summary", false); err != nil {
		t.Fatal(err)
	}
	if _, bound, err := store.BindAgentRun(ctx, jobs[0], b.PodUID); bound || !errors.Is(err, agentrun.ErrCustomAdmissionRevoked) {
		t.Fatalf("bound a revoked queued turn: %v, %v", bound, err)
	}
	if err := store.RecordAgentRun(ctx, jobs[0], agentrun.Failed, "", "custom_admission_revoked_before_start"); err != nil {
		t.Fatal(err)
	}
	if replay, err := svc.StartConversation(ctx, b, other.ConversationID, turn); err != nil || replay != restarted {
		t.Fatalf("lost accepted continuation after removal: %+v, %v", replay, err)
	}
	if _, err := svc.StartConversation(ctx, b, other.ConversationID, follow); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("detached resumable conversation admitted a fresh turn: %v", err)
	}
	if snap, err := svc.Snapshot(ctx, b, other.ConversationID); err != nil || len(snap.Runs) != 1 || snap.Runs[0].RunID != restarted.RunID {
		t.Fatalf("detached conversation lost history: %+v, %v", snap.Runs, err)
	}
}

func TestAgentRunCancelReceiptFencesStaleMissingClaim(t *testing.T) {
	for _, tc := range []struct {
		name, failure string
	}{
		{"legacy-replay", agentrun.FailureClaimUnconfirmed},
		{"v43-replay", agentrun.FailureClaimUnconfirmed},
		{"missing-before-receipt", agentrun.FailureClaimUnconfirmed},
		{"missing-after-receipt", agentrun.FailureClaimUnconfirmed},
		{"cancelled-before-receipt", ""},
		{"fresh-missing-after-receipt", agentrun.FailureClaimUnconfirmed},
		{"timeout-before-receipt", agentrun.FailureObservationUnavailable},
		{"timeout-after-receipt", agentrun.FailureObservationUnavailable},
		{"fresh-timeout-after-receipt", agentrun.FailureObservationUnavailable},
	} {
		order := tc.name
		var legacySchema int64
		switch order {
		case "legacy-replay":
			legacySchema = 42
		case "v43-replay":
			legacySchema = 43
		}
		t.Run(order, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "agent-runs.db")
			var store *Store
			if legacySchema != 0 {
				legacy, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = legacy.Close() })
				goose.SetBaseFS(migrationsFS)
				if err := goose.SetDialect("sqlite"); err != nil {
					t.Fatal(err)
				}
				if err := goose.UpTo(legacy, "migrations", legacySchema); err != nil {
					t.Fatal(err)
				}
				store = &Store{db: legacy}
				t.Cleanup(func() { _ = store.Close() })
			} else {
				store = openTestStoreAt(t, path)
			}
			scope := agentrun.Scope{Owner: "cancel-owner", WorkerID: "ctr-000000000001", PodUID: "pod-accepted"}
			if _, err := store.db.Exec(`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES (?,?,'',0,1,1)`, scope.Owner, scope.Owner); err != nil {
				t.Fatal(err)
			}
			insertWorker := `INSERT INTO containers(id,name,framework,status,owner_user_id) VALUES (?,?,'omp','running',?)`
			if legacySchema == 0 {
				insertWorker = `INSERT INTO containers(id,name,framework,status,owner_user_id,custom_enabled) VALUES (?,?,'omp','running',?,1)`
			}
			if _, err := store.db.Exec(insertWorker, scope.WorkerID, scope.WorkerID, scope.Owner); err != nil {
				t.Fatal(err)
			}
			svc := agentrun.New(store, &lostRunStart{}, slog.New(slog.DiscardHandler))
			definition := agentrun.Definition{Model: "offline/summary", SystemInstructions: "summarize", Tools: []string{}}
			if legacySchema == 43 {
				definition.Tools = []string{wire.ReportTool}
				definition.ToolPolicies = map[string]string{wire.ReportTool: "ask"}
				definition.Skills = map[string]string{"brief": "Preserve the accepted skill body."}
			}
			if legacySchema != 0 {
				tools, _ := json.Marshal(definition.Tools)
				policies, _ := json.Marshal(definition.ToolPolicies)
				skills, _ := json.Marshal(definition.Skills)
				if _, err := store.db.Exec(`INSERT INTO agent_run_definitions(owner_user_id,definition_id,revision,model,system_instructions,content_id,tools,tool_policies,skills)
					VALUES (?,'summary',1,?,?,?,?,?,?)`, scope.Owner, definition.Model, definition.SystemInstructions, definition.ContentID(),
					string(tools), string(policies), string(skills)); err != nil {
					t.Fatal(err)
				}
			} else {
				content := agentrun.ProfileContent{
					Name: "Summary", Model: definition.Model, SystemInstructions: definition.SystemInstructions,
					ProfileCapabilities: agentrun.ProfileCapabilities{
						Tools:        []string{wire.ReportTool},
						ToolPolicies: map[string]string{wire.ReportTool: "allow"},
						Skills:       map[string]string{customruntime.SkillName: ""},
					},
				}
				if _, err := store.CreateProfile(ctx, scope.Owner, "summary", "", content); err != nil {
					t.Fatal(err)
				}
				assignTestProfile(t, store, scope.Owner, scope.WorkerID, "summary")
				scope.RunCapabilities = agentrun.RunCapabilities{Report: true, CommandsV2: true, CustomRuntimeVersion: customruntime.Version}
			}
			var first agentrun.Receipt
			var err error
			if legacySchema != 0 {
				// Seed the old writer's rows, not today's admission SQL against the old schema.
				first = agentrun.Receipt{ConversationID: "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa", RunID: "bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb"}
				if _, err := store.db.Exec(`INSERT INTO agent_conversations(id,owner_user_id,worker_id,definition_id,workspace_id,discovery_revision)
					VALUES (?,?,?,'summary','work',1)`, first.ConversationID, scope.Owner, scope.WorkerID); err != nil {
					t.Fatal(err)
				}
				if _, err := store.db.Exec(`INSERT INTO agent_runs(id,conversation_id,owner_user_id,worker_id,definition_id,input,source,mode,request_key)
					VALUES (?,?,?,?,'summary','first turn','manual','interactive',?)`, first.RunID, first.ConversationID, scope.Owner, scope.WorkerID, order); err != nil {
					t.Fatal(err)
				}
			} else {
				first, err = svc.StartConversation(ctx, scope, "", agentrun.ConversationInput{
					DefinitionID: "summary", WorkspaceID: "work", MessageID: order, Input: "first turn",
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			job := agentrun.Job{Owner: scope.Owner, Run: agentrun.Run{Receipt: first, DefinitionID: "summary", Status: agentrun.Accepted}}
			var v agentrun.Version
			if legacySchema != 0 {
				v = agentrun.Version{DefinitionID: "summary", Revision: 1, ContentID: definition.ContentID()}
				if _, err := store.db.Exec(`UPDATE agent_runs SET revision=1,pod_uid=?,dispatch_at=unixepoch() WHERE id=?`, scope.PodUID, first.RunID); err != nil {
					t.Fatal(err)
				}
			} else {
				var bound bool
				v, bound, err = store.BindAgentRun(ctx, job, scope.PodUID)
				if err != nil || !bound {
					t.Fatalf("bind: %t, %v", bound, err)
				}
			}
			job.Status, job.Revision, job.PodUID = agentrun.Dispatching, v.Revision, scope.PodUID
			control := wire.Control{ConversationID: first.ConversationID, Action: "cancel", MessageID: "stop"}
			if legacySchema != 0 {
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
				scope.RunCapabilities = agentrun.RunCapabilities{Report: true, CommandsV2: true}
				defs, err := svc.Definitions(ctx, scope)
				if err != nil || len(defs) != 1 || defs[0].DefinitionID != "summary" || defs[0].Model != definition.Model {
					t.Fatalf("legacy definition missing after upgrade: %+v, %v", defs, err)
				}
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
			if legacySchema == 43 {
				migrated, bound, err := store.BindAgentRun(ctx, jobs[0], scope.PodUID)
				if err != nil || !bound || migrated.ContentID != definition.ContentID() || migrated.Revision != 1 ||
					len(migrated.Tools) != 1 || migrated.Tools[0] != wire.ReportTool || migrated.ToolPolicies[wire.ReportTool] != "ask" ||
					migrated.Skills["brief"] != definition.Skills["brief"] || len(migrated.MCPTools) != 0 {
					t.Fatalf("v43 definition changed across upgrade: %+v, bound=%t, err=%v", migrated, bound, err)
				}
				return
			}
			if err := store.RecordAgentRun(ctx, jobs[0], agentrun.Failed, "", "worker_unavailable_before_start"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestConversationTextDeltaNegotiationAndLegacyMaterialization(t *testing.T) {
	store := openTestStore(t)
	ctx := t.Context()
	const owner = "delta-owner"
	scope := agentrun.Scope{Owner: owner, WorkerID: "ctr-000000000010", PodUID: "pod-delta",
		RunCapabilities: agentrun.RunCapabilities{CustomRuntimeVersion: customruntime.Version}}
	if _, err := store.db.Exec(`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES (?,?,'',0,1,1)`, owner, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO containers(id,name,framework,status,owner_user_id,custom_enabled) VALUES (?,?,'omp','running',?,1)`, scope.WorkerID, scope.WorkerID, owner); err != nil {
		t.Fatal(err)
	}
	svc := agentrun.New(store, &lostRunStart{}, slog.New(slog.DiscardHandler))
	if _, err := store.CreateProfile(ctx, owner, "summary", "", agentrun.ProfileContent{
		Name: "Summary", Model: "offline/summary", SystemInstructions: "summarize",
	}); err != nil {
		t.Fatal(err)
	}
	assignTestProfile(t, store, owner, scope.WorkerID, "summary")
	receipt, err := svc.StartConversation(ctx, scope, "", agentrun.ConversationInput{
		DefinitionID: "summary", WorkspaceID: "ws-1", MessageID: "msg-1", Input: "write 64kb",
	})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := store.PendingAgentRuns(ctx)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("pending = %+v, %v", jobs, err)
	}
	job := jobs[0]
	v, bound, err := store.BindAgentRun(ctx, job, scope.PodUID)
	if err != nil || !bound {
		t.Fatalf("bind: %v, %v", bound, err)
	}
	job.Status, job.Revision = agentrun.Dispatching, v.Revision

	// Emit a 64 KiB reply across 240 chunks (1 initial text + 239 textDelta) + 1 usage-only empty textDelta.
	const totalBytes = 64 << 10
	const updates = 240
	chunkSize := totalBytes / updates
	rem := totalBytes % updates
	firstText := strings.Repeat("A", chunkSize+rem)
	deltaText := strings.Repeat("B", chunkSize)
	emptyDelta := ""
	outTokens := int64(16384)
	itemID := job.RunID + ":assistant:1"

	var expectedTexts []string
	var running strings.Builder
	events := make([]wire.Event, 0, updates+1)
	running.WriteString(firstText)
	expectedTexts = append(expectedTexts, running.String())
	events = append(events, wire.Event{Seq: 1, RunID: job.RunID, Type: "assistant", ID: itemID, Text: &firstText})
	for i := 1; i < updates; i++ {
		d := deltaText
		running.WriteString(d)
		expectedTexts = append(expectedTexts, running.String())
		events = append(events, wire.Event{Seq: int64(i + 1), RunID: job.RunID, Type: "assistant", ID: itemID, TextDelta: &d})
	}
	expectedTexts = append(expectedTexts, running.String())
	events = append(events, wire.Event{
		Seq: updates + 1, RunID: job.RunID, Type: "assistant", ID: itemID, TextDelta: &emptyDelta,
		Usage: &wire.Usage{OutputTokens: &outTokens, ThinkingLevel: "medium"},
	})

	if committed, err := store.RecordRunObservation(ctx, job, agentrun.Running, "", "", events); err != nil || !committed {
		t.Fatalf("RecordRunObservation: committed=%v err=%v", committed, err)
	}

	// 1. Delta-capable reader (scope.EventDelta = true) receives compact textDelta events (< 2x amplification).
	deltaScope := scope
	deltaScope.EventDelta = true
	snapDelta, err := svc.Snapshot(ctx, deltaScope, receipt.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	var allDelta []json.RawMessage
	allDelta = append(allDelta, snapDelta.Events...)
	for cursor := snapDelta.Cursor; cursor < snapDelta.SnapshotCursor; {
		page, err := svc.Events(ctx, deltaScope, receipt.ConversationID, cursor, &snapDelta.SnapshotCursor)
		if err != nil {
			t.Fatal(err)
		}
		allDelta = append(allDelta, page.Events...)
		cursor = page.Cursor
	}
	var deltaBytes int
	var deltaAssistants int
	var lastDeltaEv wire.Event
	for _, raw := range allDelta {
		var ev wire.Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Type == "assistant" {
			deltaBytes += len(raw)
			deltaAssistants++
			lastDeltaEv = ev
		}
	}
	if deltaAssistants != updates+1 {
		t.Fatalf("delta assistant count = %d, want %d", deltaAssistants, updates+1)
	}
	if deltaBytes >= 2*totalBytes {
		t.Fatalf("delta encoded assistant bytes = %d (>= 2x of %d)", deltaBytes, totalBytes)
	}
	if lastDeltaEv.Text != nil || lastDeltaEv.TextDelta == nil || *lastDeltaEv.TextDelta != "" ||
		lastDeltaEv.Usage == nil || lastDeltaEv.Usage.OutputTokens == nil || *lastDeltaEv.Usage.OutputTokens != outTokens {
		t.Fatalf("final delta event = %+v", lastDeltaEv)
	}

	// 2. Legacy reader (scope.EventDelta = false) receives transparently materialized full text across snapshot + paginated after > 0 reads.
	snapLegacy, err := svc.Snapshot(ctx, scope, receipt.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	var allLegacy []json.RawMessage
	allLegacy = append(allLegacy, snapLegacy.Events...)
	pages := 1
	for cursor := snapLegacy.Cursor; cursor < snapLegacy.SnapshotCursor; {
		page, err := svc.Events(ctx, scope, receipt.ConversationID, cursor, &snapLegacy.SnapshotCursor)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		allLegacy = append(allLegacy, page.Events...)
		cursor = page.Cursor
	}
	if pages < 2 {
		t.Fatalf("expected multi-page legacy backfill to exercise after>0 reconstruction, got %d page(s)", pages)
	}
	idx := 0
	var lastLegacyEv wire.Event
	for _, raw := range allLegacy {
		var ev wire.Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Type != "assistant" {
			continue
		}
		if ev.TextDelta != nil {
			t.Fatalf("legacy event %d leaked textDelta: %s", ev.Seq, raw)
		}
		if ev.Text == nil || *ev.Text != expectedTexts[idx] {
			t.Fatalf("legacy assistant event[%d] seq=%d len=%d, want len=%d", idx, ev.Seq, len(*ev.Text), len(expectedTexts[idx]))
		}
		lastLegacyEv = ev
		idx++
	}
	if idx != len(expectedTexts) {
		t.Fatalf("legacy assistant count = %d, want %d", idx, len(expectedTexts))
	}
	if lastLegacyEv.Usage == nil || lastLegacyEv.Usage.OutputTokens == nil || *lastLegacyEv.Usage.OutputTokens != outTokens || lastLegacyEv.Usage.ThinkingLevel != "medium" {
		t.Fatalf("legacy final usage lost: %+v", lastLegacyEv.Usage)
	}

	// 3. Invalid cursor still yields 409 conflict in both modes.
	if _, err := svc.Events(ctx, deltaScope, receipt.ConversationID, snapDelta.SnapshotCursor+1, nil); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("delta invalid cursor = %v, want ErrConflict", err)
	}
	if _, err := svc.Events(ctx, scope, receipt.ConversationID, snapLegacy.SnapshotCursor+1, nil); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("legacy invalid cursor = %v, want ErrConflict", err)
	}
}

func TestLegacyMaterializationHandlesJSONEscapedItemID(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	const owner = "escaped-id-owner"
	scope := agentrun.Scope{Owner: owner, WorkerID: "ctr-000000000098", PodUID: "pod-escaped",
		RunCapabilities: agentrun.RunCapabilities{CustomRuntimeVersion: customruntime.Version}}
	if _, err := store.db.Exec(`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES (?,?,'',0,1,1)`, owner, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO containers(id,name,framework,status,owner_user_id,custom_enabled) VALUES (?,?,'omp','running',?,1)`, scope.WorkerID, scope.WorkerID, owner); err != nil {
		t.Fatal(err)
	}
	svc := agentrun.New(store, &lostRunStart{}, slog.New(slog.DiscardHandler))
	if _, err := store.CreateProfile(ctx, owner, "summary", "", agentrun.ProfileContent{Name: "Summary", Model: "offline/summary", SystemInstructions: "s"}); err != nil {
		t.Fatal(err)
	}
	assignTestProfile(t, store, owner, scope.WorkerID, "summary")
	receipt, err := svc.StartConversation(ctx, scope, "", agentrun.ConversationInput{
		DefinitionID: "summary", WorkspaceID: "ws-1", MessageID: "m1", Input: "go",
	})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := store.PendingAgentRuns(ctx)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("pending = %+v, %v", jobs, err)
	}
	job := jobs[0]
	v, bound, err := store.BindAgentRun(ctx, job, scope.PodUID)
	if err != nil || !bound {
		t.Fatalf("bind: %v %v", bound, err)
	}
	job.Status, job.Revision = agentrun.Dispatching, v.Revision
	// Characters '<', '>', '&' are escaped as \u003c/\u003e/\u0026 by encoding/json.
	const itemID = "answer<1>&x"
	p1, p2 := "prefix", "-suffix"
	if committed, err := store.RecordRunObservation(ctx, job, agentrun.Running, "", "", []wire.Event{
		{Seq: 1, RunID: job.RunID, Type: "assistant", ID: itemID, Text: &p1},
		{Seq: 2, RunID: job.RunID, Type: "assistant", ID: itemID, TextDelta: &p2},
	}); err != nil || !committed {
		t.Fatalf("RecordRunObservation: committed=%v err=%v", committed, err)
	}
	snap, err := svc.Snapshot(ctx, scope, receipt.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	// Read strictly after the first assistant event so reconstructAssistantText runs.
	var firstAssistantSeq int64
	for _, raw := range snap.Events {
		var ev wire.Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Type == "assistant" && ev.ID == itemID {
			firstAssistantSeq = ev.Seq
			break
		}
	}
	if firstAssistantSeq == 0 {
		t.Fatal("did not find first assistant event")
	}
	page, err := svc.Events(ctx, scope, receipt.ConversationID, firstAssistantSeq, &snap.SnapshotCursor)
	if err != nil {
		t.Fatal(err)
	}
	var got wire.Event
	found := false
	for _, raw := range page.Events {
		var ev wire.Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Type == "assistant" {
			got = ev
			found = true
		}
	}
	if !found || got.ID != itemID || got.TextDelta != nil || got.Text == nil || *got.Text != "prefix-suffix" {
		t.Fatalf("escaped ID cross-page reconstruction failed: found=%v ev=%+v", found, got)
	}
}
