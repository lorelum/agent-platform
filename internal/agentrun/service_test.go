package agentrun

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/customruntime"
)

// A throttled lookup can finish just before the old shared deadline. Binding
// must still lead to one complete Start request on the original target.
func TestStartHasBudgetAfterSlowDiscovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &dispatchResultStore{}
		target := &slowDiscoveryWorker{}
		service := New(store, target, slog.New(slog.DiscardHandler))
		job := Job{Run: Run{Status: Accepted}, AcceptedAt: time.Now()}
		if err := service.step(t.Context(), job); err != nil || target.starts != 1 || store.status != Running {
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

func (s *dispatchResultStore) RecordRunObservation(_ context.Context, _ Job, status, _, _ string, _ []wire.Event, _ ...wire.Artifact) error {
	s.status = status
	return nil
}

func TestReportTriggerDoesNotDispatchAgainstRevisionWithoutReport(t *testing.T) {
	store, worker := &dispatchResultStore{}, &missingClaimWorker{}
	s := New(store, worker, slog.New(slog.DiscardHandler))
	job := Job{Run: Run{Status: Accepted}, RequiresReport: true, AcceptedAt: time.Now()}
	if err := s.step(t.Context(), job); err != nil || worker.starts != 0 || store.status != Failed || store.failure != FailureSaveReportUnavailable {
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
	if err := s.step(t.Context(), job); err != nil || worker.starts != 1 || store.failure != FailureStartUnclaimed {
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
		if err := service.step(t.Context(), job); err != nil || store.failure != tc.failure || worker.starts != tc.starts {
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
	if err := svc.step(ctx, job); err != nil || store.status != "" {
		t.Fatalf("recent GET 404 finalized dispatch: %s, %v", store.status, err)
	}
	job.DispatchAt = time.Now().Add(-wire.RunTimeout - 2*time.Minute)
	if err := svc.step(ctx, job); !errors.Is(err, ErrUnclaimed) || store.status != Unknown || store.failure != "worker_claim_unconfirmed" {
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
