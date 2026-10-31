package environment

import "sync"

type containerOperationLocks struct {
	mu    sync.Mutex
	locks map[string]*containerOperationLock
}

type containerOperationLock struct {
	mu   sync.Mutex
	refs int
}

func newContainerOperationLocks() containerOperationLocks {
	return containerOperationLocks{locks: make(map[string]*containerOperationLock)}
}

func (l *containerOperationLocks) acquire(id string) *containerOperationLock {
	l.mu.Lock()
	defer l.mu.Unlock()
	op := l.locks[id]
	if op == nil {
		op = &containerOperationLock{}
		l.locks[id] = op
	}
	op.refs++
	return op
}

func (l *containerOperationLocks) release(id string, op *containerOperationLock) {
	l.mu.Lock()
	defer l.mu.Unlock()
	op.refs--
	if op.refs == 0 && l.locks[id] == op {
		delete(l.locks, id)
	}
}

func (l *containerOperationLocks) unlockFunc(id string, op *containerOperationLock) func() {
	return func() {
		op.mu.Unlock()
		l.release(id, op)
	}
}

// lock serializes operations for one container only. Long-running Kubernetes
// calls for different containers must remain independent.
func (l *containerOperationLocks) lock(id string) func() {
	op := l.acquire(id)
	op.mu.Lock()
	return l.unlockFunc(id, op)
}
