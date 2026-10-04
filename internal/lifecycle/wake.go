package lifecycle

import (
	"context"
	"encoding/json"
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

// RequestWake persists released -> creating and lets the existing reconciler
// finish preparation. running/creating are idempotent, without taking a long lock.
func (c *Creator) RequestWake(ctx context.Context, id string) (storage.Container, error) {
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return storage.Container{}, err
	}
	if container.Status == "running" || container.Status == "creating" {
		return container, nil
	}
	if container.Status != "released" {
		return storage.Container{}, fmt.Errorf("%w: wake rejects %s", ErrInvalidState, container.Status)
	}
	unlock, ok := c.ops.tryLock(id)
	if !ok {
		latest, err := c.store.GetContainer(ctx, id)
		if err != nil {
			return storage.Container{}, err
		}
		if latest.Status == "running" || latest.Status == "creating" {
			return latest, nil
		}
		if latest.Status != "released" {
			return storage.Container{}, fmt.Errorf("%w: wake rejects %s", ErrInvalidState, latest.Status)
		}
		return storage.Container{}, fmt.Errorf("%w: container operation in progress", storage.ErrConflict)
	}
	defer unlock()
	container, err = c.store.GetContainer(ctx, id)
	if err != nil {
		return storage.Container{}, err
	}
	if container.Status == "running" || container.Status == "creating" {
		return container, nil
	}
	if container.Status != "released" {
		return storage.Container{}, fmt.Errorf("%w: wake rejects %s", ErrInvalidState, container.Status)
	}
	if c.operator == nil || c.waiter == nil {
		return storage.Container{}, ErrOperatorUnavailable
	}
	if _, unavailable := c.runtime.(unavailableRuntimeRegistrar); unavailable {
		return storage.Container{}, ErrRuntimeUnavailable
	}
	var refs storage.K8sRefs
	if err := json.Unmarshal([]byte(container.K8sRefsJSON), &refs); err != nil || !refs.Complete || refs.Deployment == "" || refs.Service == "" || refs.ConfigMap == "" || len(refs.PVCs) != 3 {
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
