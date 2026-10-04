package lifecycle

import (
	"context"
	"errors"
	"fmt"

	"github.com/lorelum/agent-platform/internal/storage"
)

// ErrInvalidState distinguishes lifecycle guards from operation contention.
var ErrInvalidState = errors.New("lifecycle: invalid container state")

// tryLock never queues behind a long-running Kubernetes operation.
func (l *containerOperationLocks) tryLock(id string) (func(), bool) {
	l.mu.Lock()
	op := l.locks[id]
	if op == nil {
		op = &containerOperationLock{}
		l.locks[id] = op
	}
	op.refs++
	l.mu.Unlock()
	if !op.mu.TryLock() {
		l.mu.Lock()
		op.refs--
		if op.refs == 0 && l.locks[id] == op {
			delete(l.locks, id)
		}
		l.mu.Unlock()
		return nil, false
	}
	return func() {
		op.mu.Unlock()
		l.mu.Lock()
		op.refs--
		if op.refs == 0 && l.locks[id] == op {
			delete(l.locks, id)
		}
		l.mu.Unlock()
	}, true
}

// wakeOutcome is the single status matrix shared by all three RequestWake
// paths (unlocked fast path, lock-busy reread, locked reread): running/creating
// are idempotent (done), everything except released is rejected — err == nil
// && !done therefore means proceed with the wake.
func wakeOutcome(c storage.Container) (done bool, err error) {
	switch c.Status {
	case "running", "creating":
		return true, nil
	case "released":
		return false, nil
	default:
		return false, fmt.Errorf("%w: wake rejects %s", ErrInvalidState, c.Status)
	}
}

// RequestWake persists released -> creating and lets the existing reconciler
// finish preparation. running/creating are idempotent, without taking a long lock.
func (c *Creator) RequestWake(ctx context.Context, id string) (storage.Container, error) {
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return storage.Container{}, err
	}
	if done, err := wakeOutcome(container); err != nil {
		return storage.Container{}, err
	} else if done {
		return container, nil
	}
	unlock, ok := c.ops.tryLock(id)
	if !ok {
		latest, err := c.store.GetContainer(ctx, id)
		if err != nil {
			return storage.Container{}, err
		}
		if done, err := wakeOutcome(latest); err != nil {
			return storage.Container{}, err
		} else if done {
			return latest, nil
		}
		return storage.Container{}, fmt.Errorf("%w: container operation in progress", storage.ErrConflict)
	}
	defer unlock()
	container, err = c.store.GetContainer(ctx, id)
	if err != nil {
		return storage.Container{}, err
	}
	if done, err := wakeOutcome(container); err != nil {
		return storage.Container{}, err
	} else if done {
		return container, nil
	}
	if c.operator == nil || c.waiter == nil {
		return storage.Container{}, ErrOperatorUnavailable
	}
	if _, unavailable := c.runtime.(unavailableRuntimeRegistrar); unavailable {
		return storage.Container{}, ErrRuntimeUnavailable
	}
	// No CAS or queued reconcile if the released container lost its image mapping.
	if err := c.requireFrameworkImage(ctx, container.Framework); err != nil {
		return storage.Container{}, err
	}
	// "Complete implies fully populated refs" is the storage writer invariant
	// (storageRefsFromK8s); field-level authority stays in k8s.validateExistingRefs.
	// Same basis as the reconciler retry light path (refsComplete).
	if !refsComplete(container.K8sRefsJSON) {
		return storage.Container{}, fmt.Errorf("%w: wake requires complete retained resource references", ErrInvalidState)
	}
	wakeCtx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	changed, err := c.store.ConditionalWake(wakeCtx, id)
	if err != nil {
		return storage.Container{}, err
	}
	if !changed {
		return storage.Container{}, fmt.Errorf("%w: wake state changed", storage.ErrConflict)
	}
	container.Status = "creating"
	container.FailureReason = ""
	c.audit("container.transition", "container:"+id, map[string]any{"from": "released", "to": "creating", "via": "wake"})
	return container, nil
}
