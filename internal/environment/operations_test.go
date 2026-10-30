package environment

import "testing"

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
