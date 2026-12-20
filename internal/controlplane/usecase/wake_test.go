package usecase_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes/k8stest"
	storage "github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite/sqlitetest"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
)

func TestWakeAdmissionDoesNotWaitForLongOperation(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	_, creator := newLifecycleServices(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	for _, state := range []string{"running", "creating", "released"} {
		if err := createFixtureContainer(store, ctx, &environment.Container{ID: state, Name: "display-" + state, Framework: "codex", Status: state}); err != nil {
			t.Fatal(err)
		}
		unlock := creator.Lock(state)
		done := make(chan error, 1)
		go func() { _, err := creator.RequestWake(ctx, state); done <- err }()
		select {
		case err := <-done:
			if state == "released" && !errors.Is(err, apperr.ErrConflict) {
				t.Fatalf("busy released: %v", err)
			}
			if state != "released" && err != nil {
				t.Fatalf("%s: %v", state, err)
			}
		case <-time.After(time.Second):
			unlock()
			t.Fatalf("%s admission waited for provision lock", state)
		}
		unlock()
		got, err := store.GetContainer(ctx, state)
		if err != nil || got.Status != state {
			t.Fatalf("uncommitted state changed: %+v %v", got, err)
		}
	}
}
func TestWakeUsesPersistedRefsAndOnlyQueuesReconcile(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	op := &fakeOperator{}
	snapshots := &snapshotLifecycleStore{Store: store}
	creator := environment.NewService(snapshots, op, fakeWaiter{}, &fakeRegistrar{}, "agents", nil)
	configApp := agentconfig.NewApplication(store, nil, creator, nil, nil)
	_ = usecase.NewCreator(usecase.CreatorDeps{
		Store:         store,
		Environment:   creator,
		AgentConfig:   configApp,
		Lark:          connections.NewLark(store, k8stest.NewGitHubFixture(t).LarkSecrets, nil),
		MaxContainers: 10,
	})
	refs := environment.K8sRefs{Deployment: "original", Service: "original-svc", ConfigMap: "original-cm", VolumeClaims: map[string]string{"workspace": "w", "codex-home": "c", "paseo-home": "p"}, IdentitySecret: "c-paseo-identity", Complete: true, Source: "adopted"}
	rawRefs, err := json.Marshal(refs)
	if err != nil {
		t.Fatal(err)
	}
	if err := createFixtureContainer(store, ctx, &environment.Container{ID: "c", Name: "different-name", Framework: "codex", Status: "released", K8sRefsJSON: string(rawRefs)}); err != nil {
		t.Fatal(err)
	}
	got, err := creator.RequestWake(ctx, "c")
	if err != nil || got.Status != "creating" {
		t.Fatalf("admission: %+v %v", got, err)
	}
	if op.lastProvisionSpec() != nil {
		t.Fatal("admission must not provision")
	}
	again, err := creator.RequestWake(ctx, "c")
	if err != nil || again.Status != "creating" {
		t.Fatalf("replay: %+v %v", again, err)
	}
	// A released snapshot collected before wake must be reread under the same lock,
	// not execute a stale Scale 0 after admission committed creating.
	if err := store.SetContainerStatus(ctx, "c", "released"); err != nil {
		t.Fatal(err)
	}
	snapshots.afterList = func() {
		if _, err := creator.RequestWake(ctx, "c"); err != nil {
			t.Fatal(err)
		}
	}
	if err := environment.NewReconciler(creator, nil).ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, err = store.GetContainer(ctx, "c")
	if err != nil || got.Status != "running" {
		t.Fatalf("reconcile: %+v %v", got, err)
	}
	var saved environment.K8sRefs
	if err := json.Unmarshal([]byte(got.K8sRefsJSON), &saved); err != nil {
		t.Fatal(err)
	}
	if got.Name != "different-name" || saved.Deployment != refs.Deployment || !reflect.DeepEqual(saved.VolumeClaims, refs.VolumeClaims) || saved.IdentitySecret != refs.IdentitySecret || saved.Combination == nil {
		t.Fatalf("saved identity lost: %+v", got)
	}
}

func TestWakeRunWithoutTick(t *testing.T) {
	store := seedWakeRun(t)
	synctest.Test(t, func(t *testing.T) {
		waitingA := make(chan struct{})
		cancelledA := make(chan struct{})
		finishA := make(chan struct{})
		finish := sync.OnceFunc(func() { close(finishA) })
		op := newWakeRunOperator()
		creator, lists := newWakeRunService(t, store, op, wakeWaiterFunc(func(ctx context.Context, refs environment.ObjectRefs) error {
			if refs.ContainerID != "a" {
				return nil
			}
			close(waitingA)
			<-ctx.Done()
			close(cancelledA)
			<-finishA
			return ctx.Err()
		}))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- environment.NewReconciler(creator, nil).Run(ctx); close(done) }()
		defer func() { cancel(); finish(); <-done }()
		wakeEvent(t, op.listed, "startup orphan list")
		synctest.Wait()

		requestCtx, cancelRequest := context.WithCancel(t.Context())
		acceptWake(t, requestCtx, creator, "a")
		cancelRequest()
		assertWakeRefs(t, wakeEvent(t, op.resumed, "A Resume"), "a")
		wakeEvent(t, waitingA, "A WaitReady")
		acceptWake(t, t.Context(), creator, "a")
		acceptWake(t, t.Context(), creator, "b")
		assertWakeRefs(t, wakeEvent(t, op.resumed, "B Resume while A waits"), "b")
		synctest.Wait()
		assertWakeState(t, store, "b", "running")
		assertWakeState(t, store, "a", "creating")
		if got, err := creator.RequestWake(t.Context(), "b"); err != nil || got.Status != "running" {
			t.Fatalf("running wake replay: status=%q err=%v", got.Status, err)
		}

		cancel()
		wakeEvent(t, cancelledA, "A WaitReady cancellation")
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("Run returned before A exited WaitReady: %v", err)
		default:
		}
		if db, orphans, resumes := lists.Load(), op.orphanLists.Load(), op.resumeCalls; db != 1 || orphans != 1 || resumes != 2 {
			t.Fatalf("before any tick: DB lists=%d orphan lists=%d Resumes=%d, want 1/1/2", db, orphans, resumes)
		}
		t.Log("before any tick: 2 Resumes, 1 DB list, 1 orphan list; B running while A remained creating")
		finish()
		if err := wakeEvent(t, done, "Run exit after A finishes"); err != nil {
			t.Fatal(err)
		}
		assertWakeState(t, store, "a", "creating")
	})
}

func TestWakeDuringPeriodicCycle(t *testing.T) {
	store := seedWakeRun(t, "c")
	synctest.Test(t, func(t *testing.T) {
		op := newWakeRunOperator()
		visited := make(chan string, 3)
		finishB := make(chan struct{})
		op.beforeReconcile = func(ctx context.Context, id string) {
			if op.orphanLists.Load() != 1 {
				return
			}
			visited <- id
			if id != "b" {
				return
			}
			select {
			case <-finishB:
			case <-ctx.Done():
			}
		}
		waiting := make(chan string, 2)
		finish := make(chan struct{})
		creator, lists := newWakeRunService(t, store, op, wakeWaiterFunc(func(ctx context.Context, refs environment.ObjectRefs) error {
			waiting <- refs.ContainerID
			select {
			case <-finish:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- environment.NewReconciler(creator, nil).Run(ctx); close(done) }()
		defer func() { cancel(); <-done }()
		wakeEvent(t, op.listed, "startup orphan list")
		synctest.Wait()
		time.Sleep(environment.DefaultReconcileInterval) // Advance the fake clock by one tick.
		for range 3 {
			wakeEvent(t, visited, "periodic visits with B blocked")
		}
		for _, id := range []string{"a", "c"} {
			creator.Lock(id)() // This ID has released its periodic lock; B still owns its lock.
			acceptWake(t, t.Context(), creator, id)
		}
		if got := op.orphanLists.Load(); got != 1 {
			t.Fatalf("cycle completed while B was blocked: orphan lists=%d, want only startup", got)
		}
		close(finishB)
		wakeEvent(t, op.listed, "periodic orphan list")
		resumed := make(map[string]bool)
		for range 2 {
			wakeEvent(t, waiting, "both IDs from one batch reach WaitReady")
			refs := wakeEvent(t, op.resumed, "Resume after periodic visit")
			assertWakeRefs(t, refs, refs.ContainerID)
			resumed[refs.ContainerID] = true
		}
		if !reflect.DeepEqual(resumed, map[string]bool{"a": true, "c": true}) {
			t.Fatalf("resumed=%v, want A and C", resumed)
		}
		acceptWake(t, t.Context(), creator, "a")
		synctest.Wait()
		// Advance the fake clock to overlap A's in-flight recovery with the next tick.
		time.Sleep(environment.DefaultReconcileInterval)
		wakeEvent(t, op.listed, "next periodic orphan list while A and C wait")
		close(finish)
		synctest.Wait()
		assertWakeState(t, store, "a", "running")
		assertWakeState(t, store, "c", "running")
		if db, orphans, resumes := lists.Load(), op.orphanLists.Load(), op.resumeCalls; db != 3 || orphans != 3 || resumes != 2 {
			t.Fatalf("startup plus two ticks: DB lists=%d orphan lists=%d Resumes=%d, want 3/3/2", db, orphans, resumes)
		}
		t.Log("startup plus two ticks: A and C both reached WaitReady from one batch, each resumed once; 3 DB lists and 3 orphan lists")
	})
}

func seedWakeRun(t *testing.T, extraIDs ...string) *storage.Store {
	t.Helper()
	store := openLifecycleStore(t)
	ctx := t.Context()
	for _, id := range append([]string{"a", "b"}, extraIDs...) {
		if err := createFixtureContainer(store, ctx, &environment.Container{ID: id, Name: id, Framework: "codex", Status: "released"}); err != nil {
			t.Fatal(err)
		}
		refs := environment.K8sRefs{Deployment: id + "-retained", Service: id + "-svc", ConfigMap: id + "-cm", VolumeClaims: map[string]string{"workspace": id + "-data", "paseo-home": id + "-paseo"}, IdentitySecret: id + "-identity", Complete: true, Source: "adopted"}
		if err := store.SetK8sRefs(ctx, id, refs); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

func newWakeRunService(t *testing.T, store *storage.Store, op *wakeRunOperator, waiter environment.ReadyWaiter) (*environment.Service, *atomic.Int32) {
	t.Helper()
	var lists atomic.Int32
	snapshots := &snapshotLifecycleStore{Store: store, afterList: func() { lists.Add(1) }}
	creator := environment.NewService(snapshots, op, waiter, &fakeRegistrar{}, "agents", nil)
	configApp := agentconfig.NewApplication(store, nil, creator, nil, nil)
	_ = usecase.NewCreator(usecase.CreatorDeps{
		Store:         store,
		Environment:   creator,
		AgentConfig:   configApp,
		Lark:          connections.NewLark(store, k8stest.NewGitHubFixture(t).LarkSecrets, nil),
		MaxContainers: 10,
	})
	return creator, &lists
}

func acceptWake(t *testing.T, ctx context.Context, creator *environment.Service, id string) {
	t.Helper()
	if got, err := creator.RequestWake(ctx, id); err != nil || got.Status != "creating" {
		t.Fatalf("wake %s: status=%q err=%v", id, got.Status, err)
	}
}

func assertWakeState(t *testing.T, store *storage.Store, id, state string) {
	t.Helper()
	if got, err := store.GetContainer(t.Context(), id); err != nil || got.Status != state {
		t.Fatalf("%s status=%q err=%v, want %q", id, got.Status, err, state)
	}
}

func assertWakeRefs(t *testing.T, refs environment.ObjectRefs, id string) {
	t.Helper()
	if refs.ContainerID != id || refs.Deployment != id+"-retained" || refs.VolumeClaims["workspace"] != id+"-data" || refs.IdentitySecret != id+"-identity" {
		t.Fatalf("Resume %s used wrong retained refs: %+v", id, refs)
	}
}

func wakeEvent[T any](t *testing.T, events <-chan T, description string) T {
	t.Helper()
	select {
	case result := <-events:
		return result
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
		var zero T
		return zero
	}
}

type wakeWaiterFunc func(context.Context, environment.ObjectRefs) error

func (f wakeWaiterFunc) WaitReady(ctx context.Context, refs environment.ObjectRefs) error {
	return f(ctx, refs)
}

type wakeRunOperator struct {
	*fakeOperator
	beforeReconcile func(context.Context, string)
	listed          chan struct{}
	resumed         chan environment.ObjectRefs
	orphanLists     atomic.Int32
}

func newWakeRunOperator() *wakeRunOperator {
	return &wakeRunOperator{fakeOperator: &fakeOperator{}, listed: make(chan struct{}, 4), resumed: make(chan environment.ObjectRefs, 4)}
}

func (op *wakeRunOperator) Reconcile(ctx context.Context, spec environment.WorkerSpec) (environment.ReconcileResult, error) {
	if op.beforeReconcile != nil {
		op.beforeReconcile(ctx, spec.ContainerID)
	}
	return op.fakeOperator.Reconcile(ctx, spec)
}

func (op *wakeRunOperator) Resume(ctx context.Context, spec environment.WorkerSpec, refs environment.ObjectRefs) (environment.ObjectRefs, error) {
	result, err := op.fakeOperator.Resume(ctx, spec, refs)
	op.resumed <- refs
	return result, err
}

func (op *wakeRunOperator) ListManaged(ctx context.Context) ([]environment.ObjectRefs, error) {
	refs, err := op.fakeOperator.ListManaged(ctx)
	op.orphanLists.Add(1)
	op.listed <- struct{}{}
	return refs, err
}

func TestWakeRejectsAbsentIncompleteAndInvalidStates(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	_, creator := newLifecycleServices(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	if _, err := creator.RequestWake(ctx, "absent"); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("absent: %v", err)
	}
	for _, state := range []string{"released", "failed", "deleting"} {
		if err := createFixtureContainer(store, ctx, &environment.Container{ID: state, Name: state, Framework: "codex", Status: state}); err != nil {
			t.Fatal(err)
		}
		if _, err := creator.RequestWake(ctx, state); !errors.Is(err, environment.ErrInvalidState) {
			t.Fatalf("%s: %v", state, err)
		}
	}
}

// The production dispatch decision survives a process boundary: complete refs
// never become partial on interruption or failure, so retries cannot create PVCs.
func TestRetainedRecoverySurvivesRestartAndRetry(t *testing.T) {
	for _, failure := range []string{"canceled", "quota", "runtime", "missing"} {
		t.Run(failure, func(t *testing.T) {
			ctx := context.Background()
			store, path := sqlitetest.New(t)
			refs := environment.K8sRefs{Deployment: "original-dep", Service: "original-svc", ConfigMap: "original-cm", VolumeClaims: map[string]string{"workspace": "original-w", "codex-home": "original-c", "paseo-home": "original-p"}, IdentitySecret: "ctr-original-paseo-identity", Complete: true, Source: "adopted"}
			rawRefs, err := json.Marshal(refs)
			if err != nil {
				t.Fatal(err)
			}
			if err := createFixtureContainer(store, ctx, &environment.Container{ID: "ctr-original", Name: "display-not-id", Framework: "codex", Status: "released", K8sRefsJSON: string(rawRefs)}); err != nil {
				t.Fatal(err)
			}
			before, _ := store.GetContainer(ctx, "ctr-original")
			op := &fakeOperator{}
			reg := environment.RuntimeRegistrar(&fakeRegistrar{})
			waiter := environment.ReadyWaiter(fakeWaiter{})
			runCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			switch failure {
			case "canceled":
				waiter = cancelReadyWaiter{cancel: cancel}
			case "quota":
				op.resumeErr = environment.ErrQuotaExceeded
			case "runtime":
				reg = failingRecoveryRegistrar{fakeRegistrar: &fakeRegistrar{}}
			case "missing":
				op.resumeErr = environment.ErrObjectNotFound
			}
			_, creator := newLifecycleServices(store, op, waiter, &fakeRegistrar{}, lifecycleConfig(), nil)
			if _, err := creator.RequestWake(ctx, "ctr-original"); err != nil {
				t.Fatal(err)
			}
			_, creator = newLifecycleServices(store, op, waiter, reg, lifecycleConfig(), nil)
			if err := environment.NewReconciler(creator, nil).ReconcileOnce(runCtx); err != nil {
				t.Fatal(err)
			}
			failed, err := store.GetContainer(ctx, "ctr-original")
			if err != nil {
				t.Fatal(err)
			}
			if failed.K8sRefsJSON != before.K8sRefsJSON {
				t.Fatalf("recovery changed durable identity: %s", failed.K8sRefsJSON)
			}
			if failure == "canceled" && failed.Status != "creating" {
				t.Fatalf("canceled state=%s", failed.Status)
			}
			if failure != "canceled" && failed.Status != "failed" {
				t.Fatalf("failure state=%s", failed.Status)
			}
			if failure == "missing" && failed.FailureReason != environment.FailureReasonObjectMissing {
				t.Fatalf("missing data reason=%s", failed.FailureReason)
			}
			if provision, _, _ := op.calls(); provision != 0 {
				t.Fatal("retained path called fresh Provision")
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			store, err = storage.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			ageStoreContainer(t, path, "ctr-original")
			nextOp := &fakeOperator{}
			_, next := newLifecycleServices(store, nextOp, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
			if err := environment.NewReconciler(next, nil).ReconcileOnce(ctx); err != nil {
				t.Fatal(err)
			}
			after, err := store.GetContainer(ctx, "ctr-original")
			if err != nil {
				t.Fatal(err)
			}
			if after.K8sRefsJSON != before.K8sRefsJSON {
				t.Fatalf("retry changed identity: %s", after.K8sRefsJSON)
			}
			nextOp.mu.Lock()
			resumes := nextOp.resumeCalls
			nextOp.mu.Unlock()
			if failure == "missing" {
				if after.Status != "failed" || resumes != 0 {
					t.Fatal("missing retained resource must not retry into fresh creation")
				}
			} else {
				if after.Status != "running" || resumes != 1 {
					t.Fatalf("restart did not use Resume: state=%s calls=%d", after.Status, resumes)
				}
			}
			if provision, _, _ := nextOp.calls(); provision != 0 {
				t.Fatal("reopened dispatch called Provision")
			}
		})
	}
}

type cancelReadyWaiter struct{ cancel context.CancelFunc }

func (w cancelReadyWaiter) WaitReady(ctx context.Context, _ environment.ObjectRefs) error {
	w.cancel()
	return ctx.Err()
}

func TestStaleCreateSnapshotCannotReprovisionRetainedWorker(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	op := &fakeOperator{}
	if err := createFixtureContainer(store, ctx, &environment.Container{ID: "ctr-stale", Name: "different", Framework: "codex", Status: "creating"}); err != nil {
		t.Fatal(err)
	}
	snapshots := &snapshotLifecycleStore{Store: store, afterList: func() {
		if err := store.SetContainerStatus(ctx, "ctr-stale", "running"); err != nil {
			t.Fatal(err)
		}
	}}
	creator := environment.NewService(snapshots, op, fakeWaiter{}, &fakeRegistrar{}, "agents", nil)
	if err := environment.NewReconciler(creator, nil).ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if n, _, _ := op.calls(); n != 0 {
		t.Fatal("stale create triggered new Provision")
	}
}

type failingRecoveryRegistrar struct{ *fakeRegistrar }

func (f failingRecoveryRegistrar) Register(context.Context, string, environment.ObjectRefs) error {
	return environment.ErrRuntimeUnavailable
}
