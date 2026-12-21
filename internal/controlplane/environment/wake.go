package environment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

// ErrInvalidState distinguishes lifecycle guards from operation contention.
var ErrInvalidState = errors.New("lifecycle: invalid container state")

// wakeOutcome is the single status matrix shared by all three RequestWake
// paths (unlocked fast path, lock-busy reread, locked reread): running/creating
// are idempotent (done), everything except released is rejected — err == nil
// && !done therefore means proceed with the wake.
func wakeOutcome(c Container) (done bool, err error) {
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
func (c *Service) RequestWake(ctx context.Context, id string) (Container, error) {
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return Container{}, err
	}
	if done, err := wakeOutcome(container); err != nil {
		return Container{}, err
	} else if done {
		return container, nil
	}
	unlock, ok := c.ops.tryLock(id)
	if !ok {
		latest, err := c.store.GetContainer(ctx, id)
		if err != nil {
			return Container{}, err
		}
		if done, err := wakeOutcome(latest); err != nil {
			return Container{}, err
		} else if done {
			return latest, nil
		}
		return Container{}, fmt.Errorf("%w: container operation in progress", apperr.ErrConflict)
	}
	accepted := false
	defer func() {
		unlock()
		if accepted {
			c.notifyWake(id)
		}
	}()
	container, err = c.store.GetContainer(ctx, id)
	if err != nil {
		return Container{}, err
	}
	if done, err := wakeOutcome(container); err != nil {
		return Container{}, err
	} else if done {
		return container, nil
	}
	if c.operator == nil || c.waiter == nil {
		return Container{}, ErrOperatorUnavailable
	}
	if _, unavailable := c.runtime.(unavailableRuntimeRegistrar); unavailable {
		return Container{}, ErrRuntimeUnavailable
	}
	// Wake retains the accepted instance combination, never the shared candidate.
	var target K8sRefs
	if err := json.Unmarshal([]byte(container.K8sRefsJSON), &target); err != nil || target.Combination == nil {
		return Container{}, fmt.Errorf("%w: verified fixed combination required before wake", ErrInvalidState)
	}
	// "Complete implies fully populated refs" is the storage writer invariant
	// (storageRefsFromK8s); field-level authority stays in k8s.validateExistingRefs.
	// Same basis as the reconciler retry light path (refsComplete).
	if err := target.ValidateStorageLayout(c.bridge != nil); err != nil {
		return Container{}, fmt.Errorf("%w: %w", err, apperr.ErrConflict)
	}
	if err := target.Combination.ValidateBridgeMode(c.bridge != nil); err != nil {
		return Container{}, err
	}
	if !refsComplete(container.K8sRefsJSON) {
		return Container{}, fmt.Errorf("%w: wake requires complete retained resource references", ErrInvalidState)
	}
	if _, _, err := c.drainRunRelease(ctx, container); err != nil {
		return Container{}, fmt.Errorf("Worker release has not settled: %w", errors.Join(apperr.ErrConflict, err))
	}
	wakeCtx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	changed, err := c.store.ConditionalWake(wakeCtx, id)
	if err != nil {
		return Container{}, err
	}
	if !changed {
		return Container{}, fmt.Errorf("%w: wake state changed", apperr.ErrConflict)
	}
	accepted = true
	c.notifyPaseoStateChange()
	container.Status = "creating"
	container.FailureReason = ""
	c.AuditFor(ctx, "container.transition", "container:"+id, map[string]any{"from": "released", "to": "creating", "via": "wake"})
	return container, nil
}
