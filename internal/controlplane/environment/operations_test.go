package environment

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/support/audit"
)

func TestTryLockFailureReleasesLockEntry(t *testing.T) {
	locks := newContainerOperationLocks()
	unlockA := locks.lock("a")

	if unlock, ok := locks.tryLock("a"); ok {
		unlock()
		t.Fatal("same-container tryLock succeeded while held")
	}

	unlockB, ok := locks.tryLock("b")
	if !ok {
		t.Fatal("different-container tryLock blocked by held lock")
	}
	unlockB()
	unlockA()

	if len(locks.locks) != 0 {
		t.Fatalf("lock entries leaked: %d remain", len(locks.locks))
	}
}

func TestOperationWaitCancellationAndIsolation(t *testing.T) {
	locks := newContainerOperationLocks()
	unlock := locks.lock("a")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		release, err := locks.wait(ctx, "a")
		if release != nil {
			release()
		}
		done <- err
	}()
	other, err := locks.wait(context.Background(), "b")
	if err != nil {
		t.Fatal(err)
	}
	other()
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting request not cancelled: %v", err)
	}
	unlock()
	// Cancellation already visible before acquisition must win over a free lock.
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	if release, err := locks.wait(cancelled, "a"); !errors.Is(err, context.Canceled) {
		if release != nil {
			release()
		}
		t.Fatalf("cancelled request acquired free lock: %v", err)
	}
	if len(locks.locks) != 0 {
		t.Fatalf("cancelled wait leaked lock references: %d", len(locks.locks))
	}
	release, ok := locks.tryLock("a")
	if !ok {
		t.Fatal("cancelled waiter retained lock")
	}
	release()
}

func TestReconcileDefersBusyContainer(t *testing.T) {
	service := NewService(nil, nil, nil, nil, "", nil)
	unlock := service.Lock("busy")
	defer unlock()
	reconciler := NewReconciler(service, slog.Default())
	done := make(chan struct{})
	go func() {
		reconciler.reconcileContainer(context.Background(), "busy", false)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("periodic reconcile queued behind a user operation")
	}
}

type fakeReconcilerStore struct {
	mu           sync.Mutex
	containers   map[string]Container
	listErr      error
	getErr       map[string]error
	failedReason map[string]string
}

func (s *fakeReconcilerStore) CreateContainer(context.Context, *Container) error { return nil }
func (s *fakeReconcilerStore) GetContainer(_ context.Context, id string) (Container, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.getErr[id]; err != nil {
		return Container{}, err
	}
	c, ok := s.containers[id]
	if !ok {
		return Container{}, apperr.ErrNotFound
	}
	return c, nil
}
func (s *fakeReconcilerStore) ListContainers(context.Context) ([]Container, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listErr != nil {
		return nil, s.listErr
	}
	out := make([]Container, 0, len(s.containers))
	for _, c := range s.containers {
		out = append(out, c)
	}
	return out, nil
}
func (s *fakeReconcilerStore) SetContainerStatus(_ context.Context, id, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.containers[id]
	c.Status = status
	s.containers[id] = c
	return nil
}
func (s *fakeReconcilerStore) SetContainerFailure(_ context.Context, id, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failedReason == nil {
		s.failedReason = make(map[string]string)
	}
	s.failedReason[id] = reason
	c := s.containers[id]
	c.Status = "failed"
	c.FailureReason = reason
	s.containers[id] = c
	return nil
}
func (s *fakeReconcilerStore) SetK8sRefs(context.Context, string, K8sRefs) error      { return nil }
func (s *fakeReconcilerStore) SettleWorkerContent(context.Context, string) error      { return nil }
func (s *fakeReconcilerStore) RetryFailedContainer(context.Context, string) (bool, error) {
	return false, nil
}
func (s *fakeReconcilerStore) ConditionalRecover(context.Context, string) (bool, error) {
	return false, nil
}
func (s *fakeReconcilerStore) ConditionalRelease(context.Context, string, ...string) (bool, error) {
	return false, nil
}
func (s *fakeReconcilerStore) ConditionalDisableRelease(context.Context, string, ...string) (bool, error) {
	return false, nil
}
func (s *fakeReconcilerStore) ConditionalWake(context.Context, string) (bool, error) { return false, nil }
func (s *fakeReconcilerStore) SetDesiredConfigIfRevision(context.Context, string, int64, DesiredConfig) (int64, error) {
	return 0, nil
}
func (s *fakeReconcilerStore) DeleteContainer(context.Context, string) error        { return nil }
func (s *fakeReconcilerStore) AppendAuditLog(context.Context, *audit.AuditLog) error { return nil }

type fakeReconcilerOperator struct {
	reconcileFn    func(context.Context, WorkerSpec) (ReconcileResult, error)
	provisionFn    func(context.Context, WorkerSpec) (ObjectRefs, error)
	waitBridgeFn   func(context.Context, WorkerSpec, ObjectRefs) error
	syncBridgeFn   func(context.Context, WorkerSpec, ObjectRefs, func() string) error
	clearBridgeFn  func(context.Context, string) error
}

func (o *fakeReconcilerOperator) Provision(ctx context.Context, spec WorkerSpec) (ObjectRefs, error) {
	if o.provisionFn != nil {
		return o.provisionFn(ctx, spec)
	}
	return ObjectRefs{Namespace: spec.Namespace, ContainerID: spec.ContainerID, Deployment: spec.ContainerID, Service: spec.ContainerID, ConfigMap: spec.ContainerID + "-config", IdentitySecret: PaseoIdentitySecretName(spec.ContainerID), StorageLayoutVersion: StorageLayoutV2}, nil
}
func (o *fakeReconcilerOperator) Adopt(context.Context, WorkerSpec) (ObjectRefs, error) {
	return ObjectRefs{}, nil
}
func (o *fakeReconcilerOperator) Scale(context.Context, ObjectRefs, int32) error          { return nil }
func (o *fakeReconcilerOperator) Restart(context.Context, ObjectRefs) error               { return nil }
func (o *fakeReconcilerOperator) DeleteWithPVCs(context.Context, ObjectRefs) error        { return nil }
func (o *fakeReconcilerOperator) Resume(context.Context, WorkerSpec, ObjectRefs) (ObjectRefs, error) {
	return ObjectRefs{}, nil
}
func (o *fakeReconcilerOperator) Reconcile(ctx context.Context, spec WorkerSpec) (ReconcileResult, error) {
	if o.reconcileFn != nil {
		return o.reconcileFn(ctx, spec)
	}
	return ReconcileResult{Refs: ObjectRefs{Namespace: spec.Namespace, ContainerID: spec.ContainerID, Deployment: spec.ContainerID, Service: spec.ContainerID}}, nil
}
func (o *fakeReconcilerOperator) ReconcileConfig(ctx context.Context, spec WorkerSpec) (ReconcileResult, error) {
	return o.Reconcile(ctx, spec)
}
func (o *fakeReconcilerOperator) ListManaged(context.Context) ([]ObjectRefs, error) { return nil, nil }
func (o *fakeReconcilerOperator) MarkOrphan(context.Context, ObjectRefs) (bool, error) {
	return false, nil
}
func (o *fakeReconcilerOperator) WaitBridgeReady(ctx context.Context, spec WorkerSpec, refs ObjectRefs) error {
	if o.waitBridgeFn != nil {
		return o.waitBridgeFn(ctx, spec, refs)
	}
	return nil
}
func (o *fakeReconcilerOperator) SyncBridgeTarget(ctx context.Context, spec WorkerSpec, refs ObjectRefs, uid func() string) error {
	if o.syncBridgeFn != nil {
		return o.syncBridgeFn(ctx, spec, refs, uid)
	}
	return nil
}
func (o *fakeReconcilerOperator) VerifiedBridgePodUID(context.Context, WorkerSpec, ObjectRefs, string, func() string) (string, error) {
	return "pod-1", nil
}
func (o *fakeReconcilerOperator) ClearBridgeTarget(ctx context.Context, id string) error {
	if o.clearBridgeFn != nil {
		return o.clearBridgeFn(ctx, id)
	}
	return nil
}

type fakeHealthyRuntime struct{}

func (fakeHealthyRuntime) Register(context.Context, string, ObjectRefs) error      { return nil }
func (fakeHealthyRuntime) Attach(string, ObjectRefs) (bool, error)                 { return false, nil }
func (fakeHealthyRuntime) Unregister(context.Context, string) error                { return nil }
func (fakeHealthyRuntime) HealthyPodUID(id string) string                          { return "pod-" + id }

type fakeProjectionProvider struct{}

func (fakeProjectionProvider) PrepareProjection(context.Context, Container, map[string]ResidentImage) (ConfigProjection, *OMPProjection, string, error) {
	return ConfigProjection{}, nil, "", nil
}

func fixtureBridgeRefsJSON(t *testing.T, id string) string {
	t.Helper()
	raw, err := json.Marshal(K8sRefs{
		Complete:             true,
		Deployment:           id,
		Service:              id,
		ConfigMap:            id + "-config",
		IdentitySecret:       PaseoIdentitySecretName(id),
		StorageLayoutVersion: StorageLayoutV2,
		VolumeClaims:         map[string]string{"workspace": id + "-workspace", "codex-home": id + "-codex"},
		Combination: &ResidentCombination{
			Base:   ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: "baseline-v1.0"},
			Agents: map[string]ResidentImage{"codex": {Repository: "ghcr.io/example/codex-assets", Tag: "baseline-v1.0"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestReconcileOnceBoundedPeriodicConcurrencyDoesNotStarveRunningBehindCreating(t *testing.T) {
	store := &fakeReconcilerStore{containers: make(map[string]Container)}
	const creatingCount = 6
	const runningCount = 8
	for i := 0; i < creatingCount; i++ {
		id := "ctr-creating-" + string(rune('a'+i))
		store.containers[id] = Container{
			ID: id, Name: id, Framework: "codex", Status: "creating",
			K8sRefsJSON: fixtureBridgeRefsJSON(t, id),
		}
	}
	for i := 0; i < runningCount; i++ {
		id := "ctr-running-" + string(rune('a'+i))
		store.containers[id] = Container{
			ID: id, Name: id, Framework: "codex", Status: StatusRunning,
			K8sRefsJSON: fixtureBridgeRefsJSON(t, id),
		}
	}

	creatingGate := make(chan struct{})
	creatingBlocked := make(chan struct{}, creatingCount)
	var inFlight, maxInFlight, syncedRunning atomic.Int32
	allRunningDone := make(chan struct{})

	op := &fakeReconcilerOperator{
		waitBridgeFn: func(ctx context.Context, _ WorkerSpec, _ ObjectRefs) error {
			creatingBlocked <- struct{}{}
			select {
			case <-creatingGate:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		reconcileFn: func(ctx context.Context, spec WorkerSpec) (ReconcileResult, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			inFlight.Add(-1)
			return ReconcileResult{Refs: ObjectRefs{Namespace: spec.Namespace, ContainerID: spec.ContainerID, Deployment: spec.ContainerID, Service: spec.ContainerID}}, nil
		},
		syncBridgeFn: func(_ context.Context, _ WorkerSpec, _ ObjectRefs, _ func() string) error {
			if syncedRunning.Add(1) == runningCount {
				close(allRunningDone)
			}
			return nil
		},
	}

	svc := NewService(store, op, nil, fakeHealthyRuntime{}, "agents", slog.New(slog.DiscardHandler))
	svc.SetProjectionProvider(fakeProjectionProvider{})
	if err := svc.SetWorkerBridge(func(id string, _ ResidentCombination) (BridgeWorker, error) {
		return BridgeWorker{WorkerURL: "wss://central.example.internal/ws", WorkerHost: id + ".example.internal", WorkerTLSServerName: "central.example.internal"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	r := NewReconciler(svc, slog.New(slog.DiscardHandler))

	cycleDone := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() { cycleDone <- r.ReconcileOnce(ctx) }()

	// Wait until all 6 creating containers are blocked in WaitReady.
	for range creatingCount {
		select {
		case <-creatingBlocked:
		case <-ctx.Done():
			t.Fatal("timed out waiting for creating containers to block in WaitReady")
		}
	}
	// All 8 running Workers MUST complete reconcile + bridge sync while all 6 creating containers remain blocked.
	select {
	case <-allRunningDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("running Workers starved behind creating containers: synced=%d/%d", syncedRunning.Load(), runningCount)
	}
	if peak := maxInFlight.Load(); peak > defaultReconcileConcurrency || peak < 2 {
		t.Fatalf("periodic running concurrency peak = %d, want in [2, %d]", peak, defaultReconcileConcurrency)
	}
	close(creatingGate)
	if err := <-cycleDone; err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}
}

func TestReconcileRunningTransientFailurePreservesBridgeTarget(t *testing.T) {
	cases := []struct {
		name         string
		reconcileErr error
		badSpec      bool
		wantClear    bool
		wantStatus   string
	}{
		{name: "transient reconcile timeout preserves target", reconcileErr: context.DeadlineExceeded, wantClear: false, wantStatus: StatusRunning},
		{name: "transient unclassified reconcile error preserves target", reconcileErr: errors.New("503 service unavailable"), wantClear: false, wantStatus: StatusRunning},
		{name: "object not found withdraws target and fails", reconcileErr: ErrObjectNotFound, wantClear: true, wantStatus: "failed"},
		{name: "spec drift withdraws target and fails", reconcileErr: ErrSpecDrift, wantClear: true, wantStatus: "failed"},
		{name: "domain conflict withdraws target and fails", reconcileErr: ErrConflict, wantClear: true, wantStatus: "failed"},
		{name: "definitive invalid desired spec withdraws target", badSpec: true, wantClear: true, wantStatus: StatusRunning},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const id = "ctr-000000000001"
			refs := fixtureBridgeRefsJSON(t, id)
			if tc.badSpec {
				refs = `{}`
			}
			store := &fakeReconcilerStore{containers: map[string]Container{
				id: {ID: id, Name: id, Framework: "codex", Status: StatusRunning, K8sRefsJSON: refs},
			}}
			var clears atomic.Int32
			op := &fakeReconcilerOperator{
				reconcileFn: func(context.Context, WorkerSpec) (ReconcileResult, error) {
					return ReconcileResult{}, tc.reconcileErr
				},
				clearBridgeFn: func(context.Context, string) error {
					clears.Add(1)
					return nil
				},
			}
			svc := NewService(store, op, nil, fakeHealthyRuntime{}, "agents", slog.New(slog.DiscardHandler))
			svc.SetProjectionProvider(fakeProjectionProvider{})
			if err := svc.SetWorkerBridge(func(id string, _ ResidentCombination) (BridgeWorker, error) {
				return BridgeWorker{WorkerURL: "wss://central.example.internal/ws", WorkerHost: id + ".example.internal", WorkerTLSServerName: "central.example.internal"}, nil
			}); err != nil {
				t.Fatal(err)
			}
			r := NewReconciler(svc, slog.New(slog.DiscardHandler))
			r.reconcileRunning(context.Background(), store.containers[id])
			gotClears := clears.Load()
			if tc.wantClear && gotClears != 1 {
				t.Fatalf("ClearBridgeTarget calls = %d, want 1", gotClears)
			}
			if !tc.wantClear && gotClears != 0 {
				t.Fatalf("ClearBridgeTarget calls = %d, want 0 (transient error must preserve target)", gotClears)
			}
			if got := store.containers[id].Status; got != tc.wantStatus {
				t.Fatalf("container status = %q, want %q", got, tc.wantStatus)
			}
		})
	}
}
