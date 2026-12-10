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
	"github.com/lorelum/agent-platform/internal/customruntime"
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

func TestConversationDispatchUsesLatestCommandSelection(t *testing.T) {
	for _, tc := range []struct {
		name, input          string
		continuation, legacy bool
	}{
		{"revoked report on first turn", "/tool:save_report summarize", false, false},
		{"revoked skill on continuation", "/skill:daily-report summarize", true, false},
		{"legacy report remains executable", "/tool:save_report summarize", false, true},
		{"legacy skill remains executable", "/skill:daily-report summarize", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, store := t.Context(), openTestStore(t)
			const owner, worker, id = "owner", "ctr-000000000019", "daily"
			if _, err := store.db.Exec(`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision)
				VALUES ('owner','owner','',0,1,1);
				INSERT INTO containers(id,name,framework,status,owner_user_id,custom_enabled)
				VALUES ('ctr-000000000019','worker','omp','running','owner',1)`); err != nil {
				t.Fatal(err)
			}
			p := agentrun.ProfileContent{Name: "Daily", Model: "offline/summary", SystemInstructions: "Summarize the record."}
			p.Tools, p.ToolPolicies = []string{wire.ReportTool}, map[string]string{wire.ReportTool: "allow"}
			p.Skills = map[string]string{customruntime.SkillName: ""}
			runtime := customruntime.Version
			if tc.legacy {
				// The released v1 rows have no per-definition selection columns.
				if _, err := store.db.Exec(`INSERT INTO agent_run_definitions(owner_user_id,definition_id,revision,model,system_instructions,content_id,runtime_version)
					VALUES (?,?,1,?,?,'legacy-content',?)`, owner, id, p.Model, p.SystemInstructions, customruntime.LegacyVersion); err != nil {
					t.Fatal(err)
				}
				runtime = customruntime.LegacyVersion
			} else if _, err := store.CreateProfile(ctx, owner, id, "", p); err != nil {
				t.Fatal(err)
			}
			assignTestProfile(t, store, owner, worker, id)
			target := &commandDispatchWorker{starts: make(chan wire.Manifest, 2)}
			svc := agentrun.New(store, target, slog.New(slog.DiscardHandler))
			scope := agentrun.Scope{Owner: owner, WorkerID: worker, PodUID: target.PodUID(),
				RunCapabilities: agentrun.RunCapabilities{CustomRuntimeVersion: customruntime.Version, Report: true, CommandsV2: true}}
			dispatch := func(receipt agentrun.Receipt) agentrun.Run {
				t.Helper()
				wait, stop := context.WithTimeout(ctx, 3*time.Second)
				done := make(chan struct{})
				go func() { defer close(done); svc.Serve(wait) }()
				defer func() { stop(); <-done }()
				tick := time.NewTicker(10 * time.Millisecond)
				defer tick.Stop()
				for {
					run, err := svc.Get(ctx, owner, receipt.RunID)
					if err != nil {
						t.Fatal(err)
					}
					if run.Status == agentrun.Succeeded || run.Status == agentrun.Failed {
						return run
					}
					select {
					case <-wait.Done():
						t.Fatalf("dispatch did not reach a terminal state: %+v", run)
					case <-tick.C:
					}
				}
			}
			var previous agentrun.Receipt
			input := agentrun.ConversationInput{DefinitionID: id, WorkspaceID: "repo", MessageID: "command", Input: tc.input}
			if tc.continuation {
				first, err := svc.StartConversation(ctx, scope, "", agentrun.ConversationInput{
					DefinitionID: id, WorkspaceID: "repo", MessageID: "original", Input: "Establish context.",
				})
				if err != nil {
					t.Fatal(err)
				}
				if got := dispatch(first); got.Status != agentrun.Succeeded {
					t.Fatalf("initial turn: %+v", got)
				}
				<-target.starts
				previous = first
				input.DefinitionID, input.WorkspaceID = "", ""
			}
			receipt, err := svc.StartConversation(ctx, scope, previous.ConversationID, input)
			if err != nil {
				t.Fatalf("command should be accepted against its original selection: %v", err)
			}
			if !tc.legacy {
				p.Tools, p.ToolPolicies, p.Skills = []string{}, map[string]string{}, map[string]string{}
				if _, err := store.PublishProfile(ctx, owner, id, 1, p); err != nil {
					t.Fatal(err)
				}
			}
			run := dispatch(receipt)
			if !tc.legacy {
				if run.Status != agentrun.Failed || run.Failure != wire.RunCommandNotSelected || run.Revision != 2 || len(target.starts) != 0 {
					t.Fatalf("revoked command reached Worker or had wrong failure: %+v, %d Start calls", run, len(target.starts))
				}
				return
			}
			if run.Status != agentrun.Succeeded || run.Revision != 1 || len(target.starts) != 1 {
				t.Fatalf("legacy command did not reach Worker: %+v, %d Start calls", run, len(target.starts))
			}
			m := <-target.starts
			if m.RuntimeVersion != runtime || m.Input != tc.input || m.PreviousRunID != previous.RunID {
				t.Fatalf("wrong legacy manifest: %+v", m)
			}
		})
	}
}

func TestUnattendedManagedPoliciesAndInteractiveTakeover(t *testing.T) {
	ctx, store := t.Context(), openTestStore(t)
	const owner, worker, id = "owner", "ctr-000000000019", "daily"
	if _, err := store.db.Exec(`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision)
		VALUES ('owner','owner','',0,1,1);
		INSERT INTO containers(id,name,framework,status,owner_user_id,custom_enabled)
		VALUES ('ctr-000000000019','worker','omp','running','owner',1)`); err != nil {
		t.Fatal(err)
	}
	p := agentrun.ProfileContent{Name: "Daily", Model: "offline/summary", SystemInstructions: "Summarize."}
	p.Tools, p.ToolPolicies = []string{wire.ReportTool}, map[string]string{wire.ReportTool: "ask"}
	p.MCPTools = []wire.MCPToolRef{{SourceID: customruntime.MCPSourceID, ToolName: "search", Policy: "ask"}}
	if _, err := store.CreateProfile(ctx, owner, id, "", p); err != nil {
		t.Fatal(err)
	}
	assignTestProfile(t, store, owner, worker, id)
	target := &commandDispatchWorker{starts: make(chan wire.Manifest, 3), volumeMissing: true}
	svc := agentrun.New(store, target, slog.New(slog.DiscardHandler))
	dispatch := func(receipt agentrun.Receipt) agentrun.Run {
		t.Helper()
		wait, stop := context.WithTimeout(ctx, 3*time.Second)
		done := make(chan struct{})
		go func() { defer close(done); svc.Serve(wait) }()
		defer func() { stop(); <-done }()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			run, err := svc.Get(ctx, owner, receipt.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if run.Status == agentrun.Succeeded || run.Status == agentrun.Failed {
				return run
			}
			select {
			case <-wait.Done():
				t.Fatalf("dispatch did not reach terminal state: %+v", run)
			case <-tick.C:
			}
		}
	}
	submit := func(key, input string) agentrun.Receipt {
		t.Helper()
		r, err := svc.Submit(ctx, owner, agentrun.Submission{WorkerID: worker, DefinitionID: id, Input: input, RequestKey: key})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	rejected := submit("command", "/tool:save_report summarize")
	if run := dispatch(rejected); run.Status != agentrun.Failed || run.Failure != wire.ReportApprovalRequiredBeforePrompt || len(target.starts) != 0 {
		t.Fatalf("explicit unattended report: %+v, %d Worker starts", run, len(target.starts))
	}
	if replay := submit("command", "/tool:save_report summarize"); replay != rejected {
		t.Fatalf("original failed receipt changed: %+v", replay)
	}
	ordinary := submit("ordinary", "Summarize ordinary text.")
	if run := dispatch(ordinary); run.Status != agentrun.Succeeded || run.VolumeUID != "" || len(target.starts) != 1 {
		t.Fatalf("ordinary unattended text required a disabled capability: %+v", run)
	}
	if m := <-target.starts; m.Mode != wire.Unattended || m.VolumeUID != "" {
		t.Fatalf("ordinary manifest used an interactive dependency: %+v", m)
	}

	target.volumeMissing, target.mcpConfigured = false, true
	scope := agentrun.Scope{Owner: owner, WorkerID: worker, PodUID: target.PodUID(),
		RunCapabilities: agentrun.RunCapabilities{CustomRuntimeVersion: customruntime.Version, Report: true, CommandsV2: true, CustomMCPConfigured: true, PolicyOverrides: true}}
	follow, err := svc.StartConversation(ctx, scope, rejected.ConversationID, agentrun.ConversationInput{MessageID: "human", Input: "Continue manually."})
	if err != nil {
		t.Fatal(err)
	}
	if run := dispatch(follow); run.Status != agentrun.Succeeded || follow.ConversationID != rejected.ConversationID || len(target.starts) != 1 {
		t.Fatalf("manual takeover failed: %+v", run)
	}
	if m := <-target.starts; m.PreviousRunID != "" || m.Mode != wire.Interactive || m.VolumeUID != "volume" {
		t.Fatalf("takeover inherited the rejected Run or lost report authority: %+v", m)
	}
}

type commandDispatchWorker struct {
	starts                       chan wire.Manifest
	volumeMissing, mcpConfigured bool
}

func (w *commandDispatchWorker) Target(context.Context, agentrun.Job) (agentrun.Target, error) {
	return w, nil
}
func (*commandDispatchWorker) PodUID() string { return "pod-accepted" }
func (*commandDispatchWorker) Observe(context.Context, string) (wire.Observation, error) {
	return wire.Observation{}, agentrun.ErrUnclaimed
}
func (*commandDispatchWorker) Artifacts(context.Context, string, wire.ArtifactQuery) ([]wire.Artifact, error) {
	return nil, agentrun.ErrArtifactUnavailable
}
func (*commandDispatchWorker) Artifact(context.Context, string, string, wire.ArtifactQuery) ([]byte, error) {
	return nil, agentrun.ErrArtifactUnavailable
}
func (*commandDispatchWorker) CustomRuntimeVersion() string { return customruntime.Version }
func (*commandDispatchWorker) SupportsRunCommandsV2() bool  { return true }
func (w *commandDispatchWorker) ReportVolumeUID() string {
	if w.volumeMissing {
		return ""
	}
	return "volume"
}
func (w *commandDispatchWorker) CustomMCPConfigured() bool { return w.mcpConfigured }
func (*commandDispatchWorker) SupportsPolicyOverrides() bool { return true }
func (*commandDispatchWorker) ConversationCapabilities(context.Context, agentrun.Scope) (agentrun.RunCapabilities, error) {
	return agentrun.RunCapabilities{PolicyOverrides: true}, nil
}
func (w *commandDispatchWorker) Start(_ context.Context, m wire.Manifest) (wire.Observation, error) {
	w.starts <- m
	return wire.Observation{RunID: m.RunID, PodUID: w.PodUID(), Revision: m.Revision, ContentID: m.ContentID,
		RuntimeVersion: m.RuntimeVersion, Status: wire.Succeeded}, nil
}
