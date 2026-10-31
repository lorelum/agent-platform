package environment

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"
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
	service := NewService(nil, nil, nil, nil, nil, nil)
	unlock := service.Lock("busy")
	defer unlock()
	reconciler := NewReconciler(service, slog.Default())
	done := make(chan struct{})
	go func() {
		reconciler.reconcileContainer(context.Background(), Container{ID: "busy"})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("periodic reconcile queued behind a user operation")
	}
}
