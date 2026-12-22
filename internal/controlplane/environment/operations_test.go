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

type reconcilerFixtureStore struct {
	Store // Unimplemented methods panic loudly if unexpectedly called.
	mu          sync.Mutex
	containers  map[string]Container
	onListAfter func(map[string]Container)
}

func (s *reconcilerFixtureStore) GetContainer(_ context.Context, id string) (Container, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.containers[id]
	if !ok {
		return Container{}, apperr.ErrNotFound
	}
	return c, nil
}

func (s *reconcilerFixtureStore) ListContainers(context.Context) ([]Container, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Container, 0, len(s.containers))
	for _, c := range s.containers {
		out = append(out, c)
	}
	if s.onListAfter != nil {
		s.onListAfter(s.containers)
		s.onListAfter = nil
	}
	return out, nil
}

func (s *reconcilerFixtureStore) SetContainerStatus(_ context.Context, id, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.containers[id]
	c.Status = status
	s.containers[id] = c
	return nil
}

func (s *reconcilerFixtureStore) SetContainerFailure(_ context.Context, id, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.containers[id]
	c.Status = "failed"
	c.FailureReason = reason
	s.containers[id] = c
	return nil
}

func (s *reconcilerFixtureStore) SetK8sRefs(context.Context, string, K8sRefs) error      { return nil }
func (s *reconcilerFixtureStore) SettleWorkerContent(context.Context, string) error      { return nil }
func (s *reconcilerFixtureStore) AppendAuditLog(context.Context, *audit.AuditLog) error  { return nil }

type reconcilerFixtureOp struct {
	WorkerOperator // Unimplemented methods panic loudly if unexpectedly called.
	reconcileFn   func(context.Context, WorkerSpec) (ReconcileResult, error)
	waitBridgeFn  func(context.Context, WorkerSpec, ObjectRefs) error
	syncBridgeFn  func(context.Context, WorkerSpec, ObjectRefs, func() string) error
	clearBridgeFn func(context.Context, string) error
}

func (o *reconcilerFixtureOp) Provision(_ context.Context, spec WorkerSpec) (ObjectRefs, error) {
	return ObjectRefs{Namespace: spec.Namespace, ContainerID: spec.ContainerID, Deployment: spec.ContainerID, Service: spec.ContainerID, ConfigMap: spec.ContainerID + "-config", IdentitySecret: PaseoIdentitySecretName(spec.ContainerID), StorageLayoutVersion: StorageLayoutV2}, nil
}

func (o *reconcilerFixtureOp) Resume(_ context.Context, spec WorkerSpec, refs ObjectRefs) (ObjectRefs, error) {
	return refs, nil
}

func (o *reconcilerFixtureOp) Reconcile(ctx context.Context, spec WorkerSpec) (ReconcileResult, error) {
	if o.reconcileFn != nil {
		return o.reconcileFn(ctx, spec)
	}
	return ReconcileResult{Refs: ObjectRefs{Namespace: spec.Namespace, ContainerID: spec.ContainerID, Deployment: spec.ContainerID, Service: spec.ContainerID}}, nil
}

func (o *reconcilerFixtureOp) ListManaged(context.Context) ([]ObjectRefs, error) { return nil, nil }

func (o *reconcilerFixtureOp) WaitBridgeReady(ctx context.Context, spec WorkerSpec, refs ObjectRefs) error {
	if o.waitBridgeFn != nil {
		return o.waitBridgeFn(ctx, spec, refs)
	}
	return nil
}

func (o *reconcilerFixtureOp) SyncBridgeTarget(ctx context.Context, spec WorkerSpec, refs ObjectRefs, uid func() string) error {
	if o.syncBridgeFn != nil {
		return o.syncBridgeFn(ctx, spec, refs, uid)
	}
	return nil
}

func (o *reconcilerFixtureOp) VerifiedBridgePodUID(context.Context, WorkerSpec, ObjectRefs, string, func() string) (string, error) {
	return "pod-1", nil
}

func (o *reconcilerFixtureOp) ClearBridgeTarget(ctx context.Context, id string) error {
	if o.clearBridgeFn != nil {
		return o.clearBridgeFn(ctx, id)
	}
	return nil
}

type reconcilerFixtureRuntime struct{}

func (reconcilerFixtureRuntime) Register(context.Context, string, ObjectRefs) error { return nil }
func (reconcilerFixtureRuntime) Attach(string, ObjectRefs) (bool, error)            { return false, nil }
func (reconcilerFixtureRuntime) Unregister(context.Context, string) error           { return nil }
func (reconcilerFixtureRuntime) HealthyPodUID(id string) string                     { return "pod-" + id }

type reconcilerFixtureProjection struct{}

func (reconcilerFixtureProjection) PrepareProjection(context.Context, Container, map[string]ResidentImage) (ConfigProjection, *OMPProjection, string, error) {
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

func newFixtureReconciler(t *testing.T, store Store, op *reconcilerFixtureOp) *Reconciler {
	t.Helper()
	svc := NewService(store, op, nil, reconcilerFixtureRuntime{}, "agents", slog.New(slog.DiscardHandler))
	svc.SetProjectionProvider(reconcilerFixtureProjection{})
	if err := svc.SetWorkerBridge(func(id string, _ ResidentCombination) (BridgeWorker, error) {
		return BridgeWorker{WorkerURL: "wss://central.example.internal/ws", WorkerHost: id + ".example.internal", WorkerTLSServerName: "central.example.internal"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	return NewReconciler(svc, slog.New(slog.DiscardHandler))
}

func TestReconcileOncePeriodicPoolIsolationAndStateTransitions(t *testing.T) {
	t.Run("creating blocked in WaitReady never starves running Workers", func(t *testing.T) {
		store := &reconcilerFixtureStore{containers: make(map[string]Container)}
		const creatingCount = 6
		const runningCount = 8
		for i := range creatingCount {
			id := "ctr-creating-" + string(rune('a'+i))
			store.containers[id] = Container{ID: id, Name: id, Framework: "codex", Status: "creating", K8sRefsJSON: fixtureBridgeRefsJSON(t, id)}
		}
		for i := range runningCount {
			id := "ctr-running-" + string(rune('a'+i))
			store.containers[id] = Container{ID: id, Name: id, Framework: "codex", Status: StatusRunning, K8sRefsJSON: fixtureBridgeRefsJSON(t, id)}
		}

		creatingGate := make(chan struct{})
		creatingBlocked := make(chan struct{}, creatingCount)
		var inFlight, maxInFlight, syncedRunning atomic.Int32
		allRunningDone := make(chan struct{})

		op := &reconcilerFixtureOp{
			waitBridgeFn: func(ctx context.Context, _ WorkerSpec, _ ObjectRefs) error {
				creatingBlocked <- struct{}{}
				select {
				case <-creatingGate:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
			reconcileFn: func(_ context.Context, spec WorkerSpec) (ReconcileResult, error) {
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

		r := newFixtureReconciler(t, store, op)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cycleDone := make(chan error, 1)
		go func() { cycleDone <- r.ReconcileOnce(ctx) }()

		for range creatingCount {
			select {
			case <-creatingBlocked:
			case <-ctx.Done():
				t.Fatal("timed out waiting for creating containers to block in WaitReady")
			}
		}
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
	})

	t.Run("post-list released to creating transition hands off outside periodic slots", func(t *testing.T) {
		const wokenCount = defaultReconcileConcurrency + 1
		const runningCount = 4
		store := &reconcilerFixtureStore{containers: make(map[string]Container)}
		wokenIDs := make([]string, wokenCount)
		for i := range wokenCount {
			id := "ctr-wake-" + string(rune('a'+i))
			wokenIDs[i] = id
			store.containers[id] = Container{ID: id, Name: id, Framework: "codex", Status: StatusReleased, K8sRefsJSON: fixtureBridgeRefsJSON(t, id)}
		}
		for i := range runningCount {
			id := "ctr-run-" + string(rune('a'+i))
			store.containers[id] = Container{ID: id, Name: id, Framework: "codex", Status: StatusRunning, K8sRefsJSON: fixtureBridgeRefsJSON(t, id)}
		}
		// Simulate RequestWake transitioning released->creating right after ListContainers.
		store.onListAfter = func(m map[string]Container) {
			for _, id := range wokenIDs {
				c := m[id]
				c.Status = "creating"
				m[id] = c
			}
		}

		wakeGate := make(chan struct{})
		wakeBlocked := make(chan struct{}, wokenCount)
		var syncedRunning atomic.Int32
		allRunningDone := make(chan struct{})

		op := &reconcilerFixtureOp{
			waitBridgeFn: func(ctx context.Context, _ WorkerSpec, _ ObjectRefs) error {
				wakeBlocked <- struct{}{}
				select {
				case <-wakeGate:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
			syncBridgeFn: func(_ context.Context, _ WorkerSpec, _ ObjectRefs, _ func() string) error {
				if syncedRunning.Add(1) == runningCount {
					close(allRunningDone)
				}
				return nil
			},
		}

		r := newFixtureReconciler(t, store, op)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cycleDone := make(chan error, 1)
		go func() { cycleDone <- r.ReconcileOnce(ctx) }()

		for range wokenCount {
			select {
			case <-wakeBlocked:
			case <-ctx.Done():
				t.Fatal("timed out waiting for woken containers to block in WaitReady")
			}
		}
		select {
		case <-allRunningDone:
		case <-time.After(2 * time.Second):
			t.Fatalf("running Workers starved when released transitioned to creating after list: synced=%d/%d", syncedRunning.Load(), runningCount)
		}
		close(wakeGate)
		if err := <-cycleDone; err != nil {
			t.Fatalf("ReconcileOnce: %v", err)
		}
	})

	t.Run("post-list creating to running transition respects periodic concurrency bound", func(t *testing.T) {
		const count = defaultReconcileConcurrency * 2
		store := &reconcilerFixtureStore{containers: make(map[string]Container)}
		for i := range count {
			id := "ctr-promoted-" + string(rune('a'+i))
			store.containers[id] = Container{ID: id, Name: id, Framework: "codex", Status: "creating", K8sRefsJSON: fixtureBridgeRefsJSON(t, id)}
		}
		store.onListAfter = func(m map[string]Container) {
			for id, c := range m {
				c.Status = StatusRunning
				m[id] = c
			}
		}

		var inFlight, maxInFlight, reconciled atomic.Int32
		op := &reconcilerFixtureOp{
			reconcileFn: func(_ context.Context, spec WorkerSpec) (ReconcileResult, error) {
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(15 * time.Millisecond)
				inFlight.Add(-1)
				reconciled.Add(1)
				return ReconcileResult{Refs: ObjectRefs{Namespace: spec.Namespace, ContainerID: spec.ContainerID, Deployment: spec.ContainerID, Service: spec.ContainerID}}, nil
			},
		}

		r := newFixtureReconciler(t, store, op)
		if err := r.ReconcileOnce(context.Background()); err != nil {
			t.Fatalf("ReconcileOnce: %v", err)
		}
		if reconciled.Load() != count {
			t.Fatalf("reconciled = %d, want %d", reconciled.Load(), count)
		}
		if peak := maxInFlight.Load(); peak > defaultReconcileConcurrency {
			t.Fatalf("promoted creating->running bypassed periodic concurrency cap: peak=%d want<=%d", peak, defaultReconcileConcurrency)
		}
	})
}

func TestReconcileRunningTransientFailurePreservesBridgeTarget(t *testing.T) {
	cases := []struct {
		name          string
		reconcileErr  error
		refsJSON      string
		resourcesJSON string
		wantClear     bool
		wantStatus    string
	}{
		{name: "transient reconcile timeout preserves target", reconcileErr: context.DeadlineExceeded, wantClear: false, wantStatus: StatusRunning},
		{name: "transient unclassified reconcile error preserves target", reconcileErr: errors.New("503 service unavailable"), wantClear: false, wantStatus: StatusRunning},
		{name: "object not found withdraws target and fails", reconcileErr: ErrObjectNotFound, wantClear: true, wantStatus: "failed"},
		{name: "spec drift withdraws target and fails", reconcileErr: ErrSpecDrift, wantClear: true, wantStatus: "failed"},
		{name: "domain conflict withdraws target and fails", reconcileErr: ErrConflict, wantClear: true, wantStatus: "failed"},
		{name: "renderer ErrInvalidSpec withdraws target without failing container", reconcileErr: ErrInvalidSpec, wantClear: true, wantStatus: StatusRunning},
		{name: "missing refs desired spec withdraws target", refsJSON: `{}`, wantClear: true, wantStatus: StatusRunning},
		{name: "malformed resources JSON withdraws target", resourcesJSON: `{"unknownField":true}`, wantClear: true, wantStatus: StatusRunning},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const id = "ctr-000000000001"
			refs := fixtureBridgeRefsJSON(t, id)
			if tc.refsJSON != "" {
				refs = tc.refsJSON
			}
			store := &reconcilerFixtureStore{containers: map[string]Container{
				id: {ID: id, Name: id, Framework: "codex", Status: StatusRunning, K8sRefsJSON: refs, ResourcesJSON: tc.resourcesJSON},
			}}
			var clears atomic.Int32
			op := &reconcilerFixtureOp{
				reconcileFn: func(context.Context, WorkerSpec) (ReconcileResult, error) {
					return ReconcileResult{}, tc.reconcileErr
				},
				clearBridgeFn: func(context.Context, string) error {
					clears.Add(1)
					return nil
				},
			}
			r := newFixtureReconciler(t, store, op)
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
