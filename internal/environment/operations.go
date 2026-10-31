package environment

import (
	"context"
	"sync"
)

type containerOperationLocks struct {
	mu    sync.Mutex
	locks map[string]*containerOperationLock
}

type containerOperationLock struct {
	held chan struct{}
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
		op = &containerOperationLock{held: make(chan struct{}, 1)}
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
		<-op.held
		l.release(id, op)
	}
}

// lock serializes operations for one container only. Long-running Kubernetes
// calls for different containers must remain independent.
func (l *containerOperationLocks) lock(id string) func() {
	op := l.acquire(id)
	op.held <- struct{}{}
	return l.unlockFunc(id, op)
}

// wait uses the same lock as lifecycle operations; cancellation never hands a
// lock to a caller, even when release and cancellation become ready together.
func (l *containerOperationLocks) wait(ctx context.Context, id string) (func(), error) {
	op := l.acquire(id)
	select {
	case op.held <- struct{}{}:
		if err := ctx.Err(); err != nil {
			l.unlockFunc(id, op)()
			return nil, err
		}
		return l.unlockFunc(id, op), nil
	case <-ctx.Done():
		l.release(id, op)
		return nil, ctx.Err()
	}
}

func (l *containerOperationLocks) tryLock(id string) (func(), bool) {
	op := l.acquire(id)
	select {
	case op.held <- struct{}{}:
		return l.unlockFunc(id, op), true
	default:
		l.release(id, op)
		return nil, false
	}
}
