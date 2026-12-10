package sqlite

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/agentrun"
	"github.com/lorelum/agent-platform/internal/apperr"
)

func assignTestProfile(t *testing.T, store *Store, owner, worker, profile string) {
	t.Helper()
	if err := store.SetProfileAssignment(t.Context(), owner, worker, profile, true); err != nil {
		t.Fatal(err)
	}
}

func TestAgentRunRecoversLostStartFromSQLite(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	const owner = "owner-a"
	const worker = "ctr-000000000001"
	if _, err := store.db.Exec(`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision)
  VALUES (?,?,'',0,1,1)`, owner, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO containers(id,name,framework,status,owner_user_id,custom_enabled) VALUES (?,'worker','omp','running',?,1)`, worker, owner); err != nil {
		t.Fatal(err)
	}
	target := &lostRunStart{started: make(chan wire.Manifest, 1), mayComplete: make(chan struct{})}
	svc := agentrun.New(store, target, slog.New(slog.DiscardHandler))
	d := agentrun.Definition{Model: "offline/summary", SystemInstructions: "summarize v1", Tools: []string{}}
	if _, err := svc.Publish(ctx, owner, "summary", d); err != nil {
		t.Fatal(err)
	}
	assignTestProfile(t, store, owner, worker, "summary")
	req := agentrun.Submission{DefinitionID: "summary", WorkerID: worker, Input: "done: verified", RequestKey: "event-1"}
	// Simulate the submission process exiting before the process-owned dispatcher starts.
	requestCtx, requestDone := context.WithCancel(ctx)
	receipt, err := svc.Submit(requestCtx, owner, req)
	requestDone()
	if err != nil {
		t.Fatal(err)
	}
	d.SystemInstructions = "summarize v2"
	v2, err := svc.Publish(ctx, owner, "summary", d)
	if err != nil || v2.Revision != 2 {
		t.Fatalf("revised definition = %+v, %v", v2, err)
	}
	runCtx, stop := context.WithTimeout(ctx, 10*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); svc.Serve(runCtx) }()
	defer func() { stop(); <-done }()
	select {
	case first := <-target.started:
		if first.RunID != receipt.RunID || first.ConversationID != receipt.ConversationID || first.Revision != v2.Revision || first.ContentID != v2.ContentID || first.SystemInstructions != d.SystemInstructions || first.Input != req.Input {
			t.Fatalf("dispatched wrong binding: %+v", first)
		}
	case <-runCtx.Done():
		t.Fatal("no dispatch after request ended")
	}
	d.SystemInstructions = "summarize v3"
	if _, err := svc.Publish(ctx, owner, "summary", d); err != nil {
		t.Fatal(err)
	}
	if err := store.SetProfileAssignment(ctx, owner, worker, "summary", false); err != nil {
		t.Fatal(err)
	}
	newReq := req
	newReq.RequestKey = "after-removal"
	if _, err := svc.Submit(ctx, owner, newReq); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("new API work after removal = %v", err)
	}
	if replay, err := svc.Submit(ctx, owner, req); err != nil || replay != receipt {
		t.Fatalf("replay = %+v, %v", replay, err)
	}
	req.Input += " changed"
	if _, err := svc.Submit(ctx, owner, req); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("changed input replay = %v", err)
	}
	close(target.mayComplete)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		run, err := svc.Get(ctx, owner, receipt.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if run.Status == agentrun.Succeeded {
			if run.Report != "verified" || run.Revision != v2.Revision || run.ContentID != v2.ContentID || target.calls.Load() != 1 {
				t.Fatalf("recovered Run = %+v, %d starts", run, target.calls.Load())
			}
			break
		}
		select {
		case <-runCtx.Done():
			t.Fatalf("late GET observation never committed: %+v", run)
		case <-tick.C:
		}
	}
}

func TestAgentRunHistoryPagesAllSourcesAfterRemoval(t *testing.T) {
	store := openTestStore(t)
	ctx := t.Context()
	const owner, foreign, worker, definition = "owner-a", "owner-b", "ctr-000000000001", "summary"
	for i, account := range []string{owner, foreign} {
		if _, err := store.db.ExecContext(ctx, `INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision)
 VALUES (?,?,'',0,1,1)`, account, account); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `INSERT INTO agent_conversations(id,owner_user_id,worker_id,definition_id,discovery_revision)
 VALUES (?,?,?,?,?)`, account, account, worker, definition, i+1); err != nil {
			t.Fatal(err)
		}
	}
	profile, err := store.CreateProfile(ctx, owner, definition, "", agentrun.ProfileContent{
		Name: "Summary", Model: "offline/summary", SystemInstructions: "Summarize the record",
	})
	if err != nil {
		t.Fatal(err)
	}
	fixtures := []struct {
		id, account, source string
		accepted, dispatch  int64
	}{
		{"00000000-0000-0000-0000-000000000001", owner, "api", 100, 101},
		{"00000000-0000-0000-0000-000000000002", owner, "manual", 100, 102},
		{"00000000-0000-0000-0000-000000000003", owner, "continuation", 110, 111},
		{"00000000-0000-0000-0000-000000000004", owner, "trigger", 90, 91},
		{"00000000-0000-0000-0000-000000000005", foreign, "trigger", 120, 121},
	}
	for _, run := range fixtures {
		var revision any
		if run.account == owner {
			revision = profile.Revision
		}
		if _, err := store.db.ExecContext(ctx, `INSERT INTO agent_runs
 (id,conversation_id,owner_user_id,request_key,worker_id,definition_id,input,status,revision,report,accepted_at,dispatch_at,source)
 VALUES (?,?,?,?,?,?,'input','succeeded',?,'historical report',?,?,?)`,
			run.id, run.account, run.account, run.id, worker, definition, revision, run.accepted, run.dispatch, run.source); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.DeleteProfile(ctx, owner, definition, profile.Revision); err != nil {
		t.Fatal(err)
	}

	// No Worker or Worker assignment remains; neither the list nor detail needs one.
	for pageIndex, indices := range [][2]int{{2, 1}, {0, 3}} {
		cursor := ""
		if pageIndex == 1 {
			cursor = fixtures[1].id
		}
		page, err := store.ListAgentRuns(ctx, owner, cursor, 2)
		if err != nil || len(page.Items) != 2 {
			t.Fatalf("history page %d: %+v, %v", pageIndex, page, err)
		}
		for i, index := range indices {
			want, got := fixtures[index], page.Items[i]
			if got.RunID != want.id || got.Source != want.source || got.ProfileID != definition || got.WorkerID != worker ||
				got.AcceptedAt.Unix() != want.accepted || got.DispatchAt == nil || got.DispatchAt.Unix() != want.dispatch {
				t.Fatalf("history item %d/%d: %+v, want %+v", pageIndex, i, got, want)
			}
		}
		wantNext := ""
		if pageIndex == 0 {
			wantNext = fixtures[1].id
		}
		if page.NextCursor != wantNext {
			t.Fatalf("history cursor %d = %q, want %q", pageIndex, page.NextCursor, wantNext)
		}
	}
	page, err := store.ListAgentRuns(ctx, owner, fixtures[4].id, 2)
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("foreign cursor returned history: %+v, %v", page, err)
	}
	run, err := store.GetAgentRun(ctx, owner, fixtures[0].id)
	if err != nil || run.Report != "historical report" || run.ProfileID != definition ||
		run.AcceptedTime.Unix() != fixtures[0].accepted || run.DispatchTime == nil || run.DispatchTime.Unix() != fixtures[0].dispatch {
		t.Fatalf("historical Run detail: %+v, %v", run, err)
	}
}

type lostRunStart struct {
	calls       atomic.Int32
	started     chan wire.Manifest
	mayComplete chan struct{}
	manifest    wire.Manifest
}

func (w *lostRunStart) Target(_ context.Context, job agentrun.Job) (agentrun.Target, error) {
	if job.PodUID != "" && job.PodUID != w.PodUID() {
		return nil, agentrun.ErrPodReplaced
	}
	return w, nil
}
func (*lostRunStart) PodUID() string { return "pod-accepted" }
func (w *lostRunStart) Start(_ context.Context, m wire.Manifest) (wire.Observation, error) {
	w.calls.Add(1)
	w.manifest = m
	select {
	case w.started <- m:
	default:
	}
	return wire.Observation{}, io.ErrUnexpectedEOF
}
func (w *lostRunStart) Observe(ctx context.Context, id string) (wire.Observation, error) {
	select {
	case <-ctx.Done():
		return wire.Observation{}, ctx.Err()
	case <-w.mayComplete:
	}
	return wire.Observation{RunID: id, PodUID: w.PodUID(), Revision: w.manifest.Revision, ContentID: w.manifest.ContentID, Status: wire.Succeeded, Report: "verified"}, nil
}
