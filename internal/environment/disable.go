package environment

import (
	"context"
	"fmt"
	"github.com/lorelum/agent-platform/internal/apperr"
)

type DisableReleaseResult struct {
	Accepted bool   `json:"accepted"`
	Scale    string `json:"scale"`
}

// ReleaseForDisable never waits for another worker operation. Acceptance and
// stop observation are intentionally distinct; the existing reconciler owns 0.
func (c *Service) ReleaseForDisable(ctx context.Context, id string) (DisableReleaseResult, error) {
	result := DisableReleaseResult{Scale: "not-requested"}
	unlock, ok := c.ops.tryLock(id)
	if !ok {
		return result, apperr.ErrOperationBusy
	}
	defer unlock()
	worker, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return result, err
	}
	if worker.Status == "released" {
		return result, nil
	}
	if worker.Status != "running" && worker.Status != "failed" {
		return result, ErrInvalidState
	}
	if worker.Status == "failed" && worker.DisabledRelease {
		return result, fmt.Errorf("previous restore failed; explicit maintenance required: %w", ErrInvalidState)
	}
	if c.operator == nil {
		return result, ErrOperatorUnavailable
	}
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), registerTimeout)
	err = c.runtime.Unregister(opCtx, id)
	cancel()
	if err != nil {
		return result, err
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	changed, err := c.store.ConditionalDisableRelease(writeCtx, id)
	cancel()
	if err != nil {
		return result, err
	}
	if !changed {
		return result, apperr.ErrConflict
	}
	c.notifyPaseoStateChange()
	result.Accepted = true
	opCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), activateOpTimeout)
	err = c.operator.Scale(opCtx, refsFromStoredOrID(worker, c.namespace()), 0)
	cancel()
	if err != nil {
		result.Scale = "failed"
		return result, fmt.Errorf("release accepted; scale 0 failed: %w", err)
	}
	result.Scale = "requested"
	return result, nil
}
