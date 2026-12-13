package agentrun

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
)

// A throttled lookup can finish just before the old shared deadline. Binding
// must still lead to one complete Start request on the original target.
func TestStartHasBudgetAfterSlowDiscovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &dispatchResultStore{}
		target := &slowDiscoveryWorker{}
		service := New(store, target, slog.New(slog.DiscardHandler))
		job := Job{Run: Run{Status: Accepted}, AcceptedAt: time.Now()}
		if _, err := service.step(t.Context(), job); err != nil || target.starts != 1 || store.status != Running {
			t.Fatalf("after slow lookup: starts=%d status=%s err=%v", target.starts, store.status, err)
		}
	})
}

type slowDiscoveryWorker struct{ missingClaimWorker }

func (w *slowDiscoveryWorker) Target(context.Context, Job) (Target, error) {
	time.Sleep(5 * time.Second)
	return w, nil
}

func (w *slowDiscoveryWorker) Start(ctx context.Context, m wire.Manifest) (wire.Observation, error) {
	time.Sleep(2 * time.Second)
	if err := ctx.Err(); err != nil {
		return wire.Observation{}, err
	}
	w.starts++
	return wire.Observation{PodUID: w.PodUID(), Revision: m.Revision, ContentID: m.ContentID, Status: wire.Running}, nil
}

func (s *dispatchResultStore) BindAgentRun(context.Context, Job, string) (Version, bool, error) {
	return Version{Revision: 1, ContentID: "bound", Definition: s.definition}, true, nil
}

func (s *dispatchResultStore) RecordRunObservation(_ context.Context, _ Job, status, _, _ string, _ []wire.Event, _ ...wire.Artifact) (bool, error) {
	s.status = status
	return true, nil
}

func TestReportTriggerDoesNotDispatchAgainstRevisionWithoutReport(t *testing.T) {
	store, worker := &dispatchResultStore{}, &missingClaimWorker{}
	s := New(store, worker, slog.New(slog.DiscardHandler))
	job := Job{Run: Run{Status: Accepted}, RequiresReport: true, AcceptedAt: time.Now()}
	if _, err := s.step(t.Context(), job); err != nil || worker.starts != 0 || store.status != Failed || store.failure != FailureSaveReportUnavailable {
		t.Fatalf("report job dispatched against unselected report tool: starts=%d status=%s failure=%s err=%v", worker.starts, store.status, store.failure, err)
	}
}

func TestDeniedManagedSelectionsDoNotRequireWorkerToolSupply(t *testing.T) {
	store := &dispatchResultStore{definition: Definition{RuntimeVersion: customruntime.Version,
		Tools: []string{wire.ReportTool}, ToolPolicies: map[string]string{wire.ReportTool: "deny"},
		MCPTools: []wire.MCPToolRef{{SourceID: customruntime.MCPSourceID, ToolName: customruntime.MCPToolName, Policy: "deny"}},
	}}
	worker := &managedMissingClaimWorker{overrides: true}
	s := New(store, worker, slog.New(slog.DiscardHandler))
	job := Job{Run: Run{Status: Accepted}, Input: "hello", AcceptedAt: time.Now()}
	if _, err := s.step(t.Context(), job); err != nil || worker.starts != 1 || store.failure != FailureStartUnclaimed {
		t.Fatalf("ordinary prompt did not reach the Worker without tool supply: starts=%d status=%s failure=%s err=%v",
			worker.starts, store.status, store.failure, err)
	}
}

type managedMissingClaimWorker struct {
	missingClaimWorker
	overrides bool
}

func (w *managedMissingClaimWorker) Target(context.Context, Job) (Target, error) { return w, nil }
func (*managedMissingClaimWorker) CustomRuntimeVersion() string                  { return customruntime.Version }
func (w *managedMissingClaimWorker) SupportsPolicyOverrides() bool               { return w.overrides }

func TestBindChecksPolicyOverridesOnActualPod(t *testing.T) {
	for _, tc := range []struct {
		policy, failure string
		starts          int
	}{
		{"allow", FailureStartUnclaimed, 1},
		{"deny", FailurePolicyOverridesUnavailable, 0},
	} {
		store := &dispatchResultStore{definition: Definition{RuntimeVersion: customruntime.Version,
			Tools: []string{wire.ReportTool}, ToolPolicies: map[string]string{wire.ReportTool: tc.policy}}}
		worker := &managedMissingClaimWorker{}
		service := New(store, worker, slog.New(slog.DiscardHandler))
		job := Job{Run: Run{Status: Accepted, Mode: wire.Interactive, VolumeUID: "volume"}, AcceptedAt: time.Now(), Input: "hello"}
		if _, err := service.step(t.Context(), job); err != nil || store.failure != tc.failure || worker.starts != tc.starts {
			t.Fatalf("policy=%s starts=%d failure=%s err=%v", tc.policy, worker.starts, store.failure, err)
		}
	}
}

func TestUnfencedMissingClaimRemainsUncertain(t *testing.T) {
	ctx := t.Context()
	worker := &missingClaimWorker{}
	store := &dispatchResultStore{}
	svc := New(store, worker, slog.New(slog.DiscardHandler))
	job := Job{Run: Run{Status: Dispatching}, PodUID: worker.PodUID(), DispatchAt: time.Now()}
	if _, err := svc.step(ctx, job); err != nil || store.status != "" {
		t.Fatalf("recent GET 404 finalized dispatch: %s, %v", store.status, err)
	}
	job.DispatchAt = time.Now().Add(-wire.RunTimeout - 2*time.Minute)
	if _, err := svc.step(ctx, job); !errors.Is(err, ErrUnclaimed) || store.status != Unknown || store.failure != "worker_claim_unconfirmed" {
		t.Fatalf("expired GET 404 = %s/%s, %v", store.status, store.failure, err)
	}
	if worker.starts != 0 {
		t.Fatalf("started %d times despite only observing an existing binding", worker.starts)
	}
}

type dispatchResultStore struct {
	Store
	definition      Definition
	status, failure string
}

func (s *dispatchResultStore) RecordAgentRun(_ context.Context, _ Job, status, _, failure string) error {
	s.status, s.failure = status, failure
	return nil
}

type missingClaimWorker struct{ starts int }

func (w *missingClaimWorker) Target(context.Context, Job) (Target, error) { return w, nil }
func (*missingClaimWorker) PodUID() string                                { return "original-pod" }
func (w *missingClaimWorker) Start(context.Context, wire.Manifest) (wire.Observation, error) {
	w.starts++
	return wire.Observation{}, ErrStartUnclaimed
}
func (*missingClaimWorker) Observe(context.Context, string) (wire.Observation, error) {
	return wire.Observation{}, ErrUnclaimed
}

func TestLegacyPublishCannotSelectManagedRuntime(t *testing.T) {
	s := New(nil, nil, nil)
	_, err := s.Publish(t.Context(), "owner", "mine", Definition{
		Model: "offline/demo", SystemInstructions: "Report.", Tools: []string{}, RuntimeVersion: customruntime.Version,
	})
	if !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("legacy caller selected the managed runtime: %v", err)
	}
}

// Both Runs share a worker. The high-volume Run must advance multiple durable
// pages without monopolizing a pass or replaying its cursor on the next pass.
func TestEventBacklogAndShortRunSharePass(t *testing.T) {
	store := &pagedRuns{cursor: map[string]int64{"long": 0, "short": 0}}
	svc := New(store, store, slog.New(slog.DiscardHandler))
	svc.reconcile(t.Context())
	if store.cursor["short"] != 1 || store.cursor["long"] <= 1 || store.cursor["long"] >= 12 {
		t.Fatalf("after first pass: %v", store.cursor)
	}
	for range 12 {
		svc.reconcile(t.Context())
	}
	if store.cursor["long"] != 12 || store.cursor["short"] != 1 || store.badCursor {
		t.Fatalf("final cursors %v, replay or gap: %v", store.cursor, store.badCursor)
	}
}

type pagedRuns struct {
	Store
	mu        sync.Mutex
	cursor    map[string]int64
	badCursor bool
}

func (p *pagedRuns) PendingAgentRuns(context.Context) ([]Job, error) {
	var result []Job
	for id, cursor := range p.cursor {
		if cursor == 12 || id == "short" && cursor == 1 {
			continue
		}
		result = append(result, Job{Run: Run{Receipt: Receipt{RunID: id}, Status: Running}, WorkerCursor: cursor, DispatchAt: time.Now()})
	}
	return result, nil
}

type pagedTarget struct{ Target }

func (p *pagedRuns) Target(context.Context, Job) (Target, error) { return pagedTarget{}, nil }

func (pagedTarget) ObserveEvents(_ context.Context, id string, after int64) (wire.Observation, error) {
	seq := after + 1
	return wire.Observation{RunID: id, Status: wire.Succeeded, EventCursor: seq, MoreEvents: id == "long" && seq < 12,
		Events: []wire.Event{{RunID: id, Seq: seq, Type: "assistant", ID: fmt.Sprint(seq)}}}, nil
}

func (p *pagedRuns) RecordRunObservation(_ context.Context, j Job, _, _, _ string, events []wire.Event, _ ...wire.Artifact) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(events) != 1 || events[0].Seq != p.cursor[j.RunID]+1 || j.WorkerCursor != p.cursor[j.RunID] {
		p.badCursor = true
		return false, fmt.Errorf("cursor mismatch for %s", j.RunID)
	}
	p.cursor[j.RunID] = events[0].Seq
	return true, nil
}

func TestRecordObservationValidatesTextDelta(t *testing.T) {
	store := &dispatchResultStore{}
	svc := New(store, nil, slog.New(slog.DiscardHandler))
	job := Job{
		Run:        Run{Receipt: Receipt{RunID: "run-1"}, Status: Running, Revision: 1, ContentID: "cid"},
		PodUID:     "pod-1",
		DispatchAt: time.Now(),
	}
	str := func(s string) *string { return &s }
	base := wire.Observation{RunID: "run-1", PodUID: "pod-1", Revision: 1, ContentID: "cid", Status: wire.Running, EventCursor: 1}

	// Valid assistant textDelta succeeds.
	okObs := base
	okObs.Events = []wire.Event{{Seq: 1, RunID: "run-1", Type: "assistant", ID: "a1", TextDelta: str("delta")}}
	if committed, err := svc.recordObservation(t.Context(), job, okObs); err != nil || !committed {
		t.Fatalf("valid assistant textDelta = (%v, %v), want (true, nil)", committed, err)
	}

	// Invalid: text + textDelta together, or textDelta on non-assistant.
	for _, bad := range []wire.Event{
		{Seq: 1, RunID: "run-1", Type: "assistant", ID: "a1", Text: str("a"), TextDelta: str("b")},
		{Seq: 1, RunID: "run-1", Type: "user", ID: "u1", TextDelta: str("a")},
		{Seq: 1, RunID: "run-1", Type: "tool", ID: "t1", TextDelta: str("a")},
		{Seq: 1, RunID: "run-1", Type: "permission", ID: "p1", TextDelta: str("a")},
	} {
		obs := base
		obs.Events = []wire.Event{bad}
		if _, err := svc.recordObservation(t.Context(), job, obs); err == nil {
			t.Fatalf("invalid event %+v was accepted", bad)
		}
	}
}

func TestServeFastActiveObservationAndZeroIdlePolling(t *testing.T) {
	driver := &longPollDriver{
		ev1Ch:      make(chan struct{}),
		doneCh:     make(chan struct{}),
		recordedEv: make(chan struct{}, 1),
		finished:   make(chan struct{}, 1),
	}
	svc := New(driver, driver, slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(t.Context())
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		svc.Serve(ctx)
	}()
	defer func() {
		cancel()
		<-serveDone
	}()

	// Idle: zero Worker observation requests.
	time.Sleep(120 * time.Millisecond)
	if calls := driver.observeCalls.Load(); calls != 0 {
		t.Fatalf("idle Serve performed %d Worker observations, want 0", calls)
	}

	// Activate a Run and wake Serve.
	driver.mu.Lock()
	driver.active = true
	driver.status = Running
	driver.mu.Unlock()
	start := time.Now()
	svc.wakeDispatcher()

	// Deliver first streaming event after 30ms, then terminal completion 30ms after CP records it.
	go func() {
		time.Sleep(30 * time.Millisecond)
		close(driver.ev1Ch)
		<-driver.recordedEv
		time.Sleep(30 * time.Millisecond)
		close(driver.doneCh)
	}()

	select {
	case <-driver.finished:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("active Run did not deliver events and complete within 500ms (calls=%d)", driver.observeCalls.Load())
	}
	if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
		t.Fatalf("active observation took %v, want < 500ms", elapsed)
	}
	if driver.waitUsed.Load() == 0 {
		t.Fatal("Serve did not call ObserveEventsWait")
	}
	if calls := driver.targetCalls.Load(); calls != 1 {
		t.Fatalf("continuous streaming within one window called Target %d times, want 1", calls)
	}

	// Once terminal, idle polling stays at zero new Worker observations.
	afterDoneCalls := driver.observeCalls.Load()
	time.Sleep(150 * time.Millisecond)
	if nowCalls := driver.observeCalls.Load(); nowCalls != afterDoneCalls {
		t.Fatalf("Serve kept polling Worker after completion: %d -> %d", afterDoneCalls, nowCalls)
	}
}

type longPollDriver struct {
	Store
	mu           sync.Mutex
	active       bool
	status       string
	cursor       int64
	ev1Ch        chan struct{}
	doneCh       chan struct{}
	recordedEv   chan struct{}
	finished     chan struct{}
	targetCalls  atomic.Int64
	observeCalls atomic.Int64
	waitUsed     atomic.Int64
}

func (d *longPollDriver) PendingAgentRuns(context.Context) ([]Job, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.active {
		return nil, nil
	}
	return []Job{{
		Run:          Run{Receipt: Receipt{RunID: "run-fast"}, Status: d.status, Revision: 1, ContentID: "cid-fast"},
		PodUID:       "pod-fast",
		WorkerCursor: d.cursor,
		DispatchAt:   time.Now(),
	}}, nil
}

func (d *longPollDriver) Target(context.Context, Job) (Target, error) {
	d.targetCalls.Add(1)
	return d, nil
}
func (*longPollDriver) PodUID() string                                { return "pod-fast" }
func (*longPollDriver) Start(context.Context, wire.Manifest) (wire.Observation, error) {
	return wire.Observation{}, nil
}
func (*longPollDriver) Observe(context.Context, string) (wire.Observation, error) {
	return wire.Observation{}, nil
}

func (d *longPollDriver) ObserveEventsWait(ctx context.Context, id string, after int64, wait time.Duration) (wire.Observation, error) {
	d.observeCalls.Add(1)
	if wait > 0 {
		d.waitUsed.Add(1)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	if after == 0 {
		select {
		case <-d.ev1Ch:
			text := "chunk-1"
			return wire.Observation{
				RunID: id, PodUID: "pod-fast", Revision: 1, ContentID: "cid-fast",
				Status: wire.Running, EventCursor: 1,
				Events: []wire.Event{{Seq: 1, RunID: id, Type: "assistant", ID: "a1", Text: &text}},
			}, nil
		case <-timer.C:
			return wire.Observation{RunID: id, PodUID: "pod-fast", Revision: 1, ContentID: "cid-fast", Status: wire.Running, EventCursor: 0}, nil
		case <-ctx.Done():
			return wire.Observation{}, ctx.Err()
		}
	}
	select {
	case <-d.doneCh:
		delta := "-done"
		return wire.Observation{
			RunID: id, PodUID: "pod-fast", Revision: 1, ContentID: "cid-fast",
			Status: wire.Succeeded, Report: "chunk-1-done", EventCursor: 2,
			Events: []wire.Event{{Seq: 2, RunID: id, Type: "assistant", ID: "a1", TextDelta: &delta}},
		}, nil
	case <-timer.C:
		return wire.Observation{RunID: id, PodUID: "pod-fast", Revision: 1, ContentID: "cid-fast", Status: wire.Running, EventCursor: after}, nil
	case <-ctx.Done():
		return wire.Observation{}, ctx.Err()
	}
}

func (d *longPollDriver) RecordRunObservation(_ context.Context, _ Job, status, _, _ string, events []wire.Event, _ ...wire.Artifact) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(events) > 0 {
		d.cursor = events[len(events)-1].Seq
		if d.cursor == 1 {
			select {
			case d.recordedEv <- struct{}{}:
			default:
			}
		}
	}
	d.status = status
	if status == Succeeded {
		d.active = false
		select {
		case d.finished <- struct{}{}:
		default:
		}
	}
	return true, nil
}

func TestServeWakeInterruptsActiveLongPoll(t *testing.T) {
	enteredWait := make(chan struct{}, 1)
	newJobSeen := make(chan struct{}, 1)
	var secondPending atomic.Bool
	driver := &wakeInterruptDriver{
		enteredWait:   enteredWait,
		newJobSeen:    newJobSeen,
		secondPending: &secondPending,
	}
	svc := New(driver, driver, slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(t.Context())
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		svc.Serve(ctx)
	}()
	defer func() {
		cancel()
		<-serveDone
	}()

	select {
	case <-enteredWait:
	case <-time.After(time.Second):
		t.Fatal("Serve did not enter active ObserveEventsWait")
	}

	// Simulate a newly submitted Run arriving while Run A is mid-long-poll.
	secondPending.Store(true)
	start := time.Now()
	svc.wakeDispatcher()

	select {
	case <-newJobSeen:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("wakeDispatcher did not interrupt active long-poll to dispatch new Run within 300ms")
	}
	if elapsed := time.Since(start); elapsed >= 300*time.Millisecond {
		t.Fatalf("new Run dispatch waited %v behind active long-poll", elapsed)
	}
	if driver.recordedFailures.Load() != 0 {
		t.Fatalf("interrupted long-poll recorded %d failures, want 0", driver.recordedFailures.Load())
	}
}

type wakeInterruptDriver struct {
	Store
	enteredWait      chan struct{}
	newJobSeen       chan struct{}
	secondPending    *atomic.Bool
	recordedFailures atomic.Int64
}

func (d *wakeInterruptDriver) PendingAgentRuns(context.Context) ([]Job, error) {
	jobs := []Job{{
		Run:        Run{Receipt: Receipt{RunID: "run-a"}, Status: Running, Revision: 1, ContentID: "cid-a"},
		PodUID:     "pod-a",
		DispatchAt: time.Now().Add(-time.Hour), // ensures wake-interrupt never hits claim timeout
	}}
	if d.secondPending.Load() {
		select {
		case d.newJobSeen <- struct{}{}:
		default:
		}
	}
	return jobs, nil
}

func (d *wakeInterruptDriver) Target(context.Context, Job) (Target, error) { return d, nil }
func (*wakeInterruptDriver) PodUID() string                                { return "pod-a" }
func (*wakeInterruptDriver) Start(context.Context, wire.Manifest) (wire.Observation, error) {
	return wire.Observation{}, nil
}
func (*wakeInterruptDriver) Observe(context.Context, string) (wire.Observation, error) {
	return wire.Observation{}, nil
}
func (d *wakeInterruptDriver) ObserveEventsWait(ctx context.Context, id string, after int64, wait time.Duration) (wire.Observation, error) {
	select {
	case d.enteredWait <- struct{}{}:
	default:
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return wire.Observation{}, ctx.Err()
	case <-timer.C:
		return wire.Observation{RunID: id, PodUID: "pod-a", Status: wire.Running, EventCursor: after}, nil
	}
}
func (d *wakeInterruptDriver) RecordAgentRun(context.Context, Job, string, string, string) error {
	d.recordedFailures.Add(1)
	return nil
}
func (*wakeInterruptDriver) RecordRunObservation(context.Context, Job, string, string, string, []wire.Event, ...wire.Artifact) (bool, error) {
	return false, nil
}

func TestObserveBoundTargetDoesNotHotLoopOnExistingArtifact(t *testing.T) {
	artifact := wire.Artifact{
		ID:     "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Name:   "summary.md",
		Size:   12,
		SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	driver := &existingArtifactDriver{artifact: artifact}
	svc := New(driver, driver, slog.New(slog.DiscardHandler))
	job := Job{
		Run:        Run{Receipt: Receipt{RunID: "run-art"}, Status: Running, Revision: 1, ContentID: "cid-art", VolumeUID: "vol-art"},
		PodUID:     "pod-art",
		DispatchAt: time.Now(),
	}
	progressed, err := svc.stepWithObserve(t.Context(), t.Context(), 50*time.Millisecond, job)
	if err != nil {
		t.Fatalf("stepWithObserve: %v", err)
	}
	if progressed {
		t.Fatal("quiet Run with existing artifact falsely reported progress")
	}
	if calls := driver.observeCalls.Load(); calls != 1 {
		t.Fatalf("quiet Run with existing artifact performed %d observe calls, want 1", calls)
	}
}

type existingArtifactDriver struct {
	Store
	artifact     wire.Artifact
	observeCalls atomic.Int64
}

func (d *existingArtifactDriver) Target(context.Context, Job) (Target, error) { return d, nil }
func (*existingArtifactDriver) PodUID() string                                { return "pod-art" }
func (*existingArtifactDriver) Start(context.Context, wire.Manifest) (wire.Observation, error) {
	return wire.Observation{}, nil
}
func (*existingArtifactDriver) Observe(context.Context, string) (wire.Observation, error) {
	return wire.Observation{}, nil
}
func (d *existingArtifactDriver) ObserveEventsWait(ctx context.Context, id string, after int64, wait time.Duration) (wire.Observation, error) {
	d.observeCalls.Add(1)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return wire.Observation{}, ctx.Err()
	case <-timer.C:
		return wire.Observation{
			RunID: id, PodUID: "pod-art", Revision: 1, ContentID: "cid-art",
			Status: wire.Running, EventCursor: after, Artifacts: []wire.Artifact{d.artifact},
		}, nil
	}
}
func (*existingArtifactDriver) RecordRunObservation(context.Context, Job, string, string, string, []wire.Event, ...wire.Artifact) (bool, error) {
	return true, nil
}

func TestServePrioritizesAcceptedOverFullLongPollSlots(t *testing.T) {
	driver := &fullSlotsDriver{
		waitingCount: make(chan struct{}, 16),
		ninthStarted: make(chan struct{}, 1),
	}
	svc := New(driver, driver, slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(t.Context())
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		svc.Serve(ctx)
	}()
	defer func() {
		cancel()
		<-serveDone
	}()

	// Wait until all 8 concurrent slots are occupied by active long-polls (7 Running + 1 Dispatching).
	for i := 0; i < 8; i++ {
		select {
		case <-driver.waitingCount:
		case <-time.After(time.Second):
			t.Fatalf("only %d/8 active slots entered ObserveEventsWait", i)
		}
	}

	// Accept a 9th Run (ordered AFTER the 8 earlier jobs by accepted_at) and wake Serve.
	driver.ninthAccepted.Store(true)
	start := time.Now()
	svc.wakeDispatcher()

	select {
	case <-driver.ninthStarted:
	case <-time.After(350 * time.Millisecond):
		t.Fatal("9th Accepted Run was head-of-line blocked behind 8 full long-poll slots")
	}
	if elapsed := time.Since(start); elapsed >= 350*time.Millisecond {
		t.Fatalf("9th Accepted Run waited %v behind full long-poll slots", elapsed)
	}
	if got := driver.dispatchingStarts.Load(); got != 0 {
		t.Fatalf("Dispatching Run unexpectedly re-sent Start %d times", got)
	}
}

type fullSlotsDriver struct {
	Store
	waitingCount      chan struct{}
	ninthStarted      chan struct{}
	ninthAccepted     atomic.Bool
	ninthDone         atomic.Bool
	dispatchingStarts atomic.Int64
	mu                sync.Mutex
	reportedSlot      map[string]bool
}

func (d *fullSlotsDriver) PendingAgentRuns(context.Context) ([]Job, error) {
	jobs := make([]Job, 0, 9)
	for i := 0; i < 8; i++ {
		status := Running
		if i == 7 {
			status = Dispatching
		}
		jobs = append(jobs, Job{
			Run:        Run{Receipt: Receipt{RunID: "run-active-" + string(rune('a'+i))}, Status: status, Revision: 1, ContentID: "cid"},
			PodUID:     "pod-active",
			DispatchAt: time.Now(),
		})
	}
	if d.ninthAccepted.Load() && !d.ninthDone.Load() {
		jobs = append(jobs, Job{
			Run:        Run{Receipt: Receipt{RunID: "run-accepted-9"}, DefinitionID: "summary", Status: Accepted},
			AcceptedAt: time.Now(),
			Input:      "hello",
		})
	}
	return jobs, nil
}

func (d *fullSlotsDriver) BindAgentRun(_ context.Context, j Job, _ string) (Version, bool, error) {
	return Version{DefinitionID: j.DefinitionID, Revision: 1, ContentID: "cid-9", Definition: Definition{Model: "m", SystemInstructions: "s"}}, true, nil
}
func (d *fullSlotsDriver) Target(_ context.Context, j Job) (Target, error) {
	return &fullSlotTarget{d: d, runID: j.RunID}, nil
}
func (d *fullSlotsDriver) RecordRunObservation(_ context.Context, j Job, _ string, _, _ string, _ []wire.Event, _ ...wire.Artifact) (bool, error) {
	if j.RunID == "run-accepted-9" {
		d.ninthDone.Store(true)
	}
	return true, nil
}

type fullSlotTarget struct {
	d     *fullSlotsDriver
	runID string
}

func (*fullSlotTarget) PodUID() string { return "pod-active" }
func (t *fullSlotTarget) Start(_ context.Context, m wire.Manifest) (wire.Observation, error) {
	if m.RunID == "run-active-h" {
		t.d.dispatchingStarts.Add(1)
	}
	if m.RunID == "run-accepted-9" {
		select {
		case t.d.ninthStarted <- struct{}{}:
		default:
		}
	}
	return wire.Observation{RunID: m.RunID, PodUID: "pod-active", Revision: m.Revision, ContentID: m.ContentID, Status: wire.Running}, nil
}
func (*fullSlotTarget) Observe(context.Context, string) (wire.Observation, error) {
	return wire.Observation{}, nil
}
func (t *fullSlotTarget) ObserveEventsWait(ctx context.Context, id string, after int64, wait time.Duration) (wire.Observation, error) {
	t.d.mu.Lock()
	if t.d.reportedSlot == nil {
		t.d.reportedSlot = make(map[string]bool)
	}
	if !t.d.reportedSlot[id] {
		t.d.reportedSlot[id] = true
		t.d.waitingCount <- struct{}{}
	}
	t.d.mu.Unlock()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return wire.Observation{}, ctx.Err()
	case <-timer.C:
		return wire.Observation{RunID: id, PodUID: "pod-active", Revision: 1, ContentID: "cid", Status: wire.Running, EventCursor: after}, nil
	}
}
