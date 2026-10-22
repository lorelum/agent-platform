package resident

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/storage"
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

func TestWakeAdmissionDoesNotWaitForLongOperation(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	creator := NewCreator(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	for _, state := range []string{"running", "creating", "released"} {
		if err := createFixtureContainer(store, ctx, &storage.Container{ID: state, Name: "display-" + state, Framework: "codex", Status: state}); err != nil {
			t.Fatal(err)
		}
		unlock := creator.ops.lock(state)
		done := make(chan error, 1)
		go func() { _, err := creator.RequestWake(ctx, state); done <- err }()
		select {
		case err := <-done:
			if state == "released" && !errors.Is(err, storage.ErrConflict) {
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
	creator := NewCreator(store, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	if err := createFixtureContainer(store, ctx, &storage.Container{ID: "c", Name: "different-name", Framework: "codex", Status: "released"}); err != nil {
		t.Fatal(err)
	}
	refs := storage.K8sRefs{Deployment: "original", Service: "original-svc", ConfigMap: "original-cm", VolumeClaims: map[string]string{"workspace": "w", "codex-home": "c", "paseo-home": "p"}, IdentitySecret: "c-paseo-identity", Complete: true, Source: "adopted"}
	if err := store.SetK8sRefs(ctx, "c", refs); err != nil {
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
	NewReconciler(creator, nil).reconcileContainer(ctx, storage.Container{ID: "c", Status: "released"})
	got, err = store.GetContainer(ctx, "c")
	if err != nil || got.Status != "running" {
		t.Fatalf("reconcile: %+v %v", got, err)
	}
	var saved storage.K8sRefs
	if err := json.Unmarshal([]byte(got.K8sRefsJSON), &saved); err != nil {
		t.Fatal(err)
	}
	if got.Name != "different-name" || saved.Deployment != refs.Deployment || !reflect.DeepEqual(saved.VolumeClaims, refs.VolumeClaims) || saved.IdentitySecret != refs.IdentitySecret || saved.Combination == nil {
		t.Fatalf("saved identity lost: %+v", got)
	}
}
func TestWakeRejectsAbsentIncompleteAndInvalidStates(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	creator := NewCreator(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	if _, err := creator.RequestWake(ctx, "absent"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("absent: %v", err)
	}
	for _, state := range []string{"released", "failed", "deleting"} {
		if err := createFixtureContainer(store, ctx, &storage.Container{ID: state, Name: state, Framework: "codex", Status: state}); err != nil {
			t.Fatal(err)
		}
		if _, err := creator.RequestWake(ctx, state); !errors.Is(err, ErrInvalidState) {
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
			path := filepath.Join(t.TempDir(), "persistent.db")
			store, err := storage.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.CreateFrameworkImage(ctx, &storage.FrameworkImage{Framework: "codex", Repository: "ghcr.io/example/codex-worker", Tag: "baseline-v2.15"}); err != nil {
				t.Fatal(err)
			}
			if err := createFixtureContainer(store, ctx, &storage.Container{ID: "ctr-original", Name: "display-not-id", Framework: "codex", Status: "released"}); err != nil {
				t.Fatal(err)
			}
			refs := storage.K8sRefs{Deployment: "original-dep", Service: "original-svc", ConfigMap: "original-cm", VolumeClaims: map[string]string{"workspace": "original-w", "codex-home": "original-c", "paseo-home": "original-p"}, IdentitySecret: "ctr-original-paseo-identity", Complete: true, Source: "adopted"}
			if err := store.SetK8sRefs(ctx, "ctr-original", refs); err != nil {
				t.Fatal(err)
			}
			before, _ := store.GetContainer(ctx, "ctr-original")
			op := &fakeOperator{}
			reg := RuntimeRegistrar(&fakeRegistrar{})
			waiter := ReadyWaiter(fakeWaiter{})
			runCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			switch failure {
			case "canceled":
				waiter = cancelReadyWaiter{cancel: cancel}
			case "quota":
				op.resumeErr = k8s.ErrQuotaExceeded
			case "runtime":
				reg = NewUnavailableRuntimeRegistrar()
			case "missing":
				op.resumeErr = k8s.ErrObjectNotFound
			}
			creator := NewCreator(store, op, waiter, &fakeRegistrar{}, lifecycleConfig(), nil)
			queued, err := creator.RequestWake(ctx, "ctr-original")
			if err != nil {
				t.Fatal(err)
			}
			creator.runtime = reg
			creator.provisionLockedWithContext(runCtx, queued)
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
			if failure == "missing" && failed.FailureReason != storage.FailureReasonObjectMissing {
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
			next := NewCreator(store, nextOp, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
			if err := NewReconciler(next, nil).ReconcileOnce(ctx); err != nil {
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

func (w cancelReadyWaiter) WaitReady(ctx context.Context, _ k8s.ObjectRefs) error {
	w.cancel()
	return ctx.Err()
}

func TestStaleCreateSnapshotCannotReprovisionRetainedWorker(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	op := &fakeOperator{}
	if err := createFixtureContainer(store, ctx, &storage.Container{ID: "ctr-stale", Name: "different", Framework: "codex", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	creator := NewCreator(store, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	creator.provision(storage.Container{ID: "ctr-stale", Status: "creating"})
	if n, _, _ := op.calls(); n != 0 {
		t.Fatal("stale create triggered new Provision")
	}
}
