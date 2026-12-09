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
