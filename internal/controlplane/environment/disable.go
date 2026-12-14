package environment

import (
	"context"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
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
	originalPod := c.releasePod(context.WithoutCancel(ctx), worker)
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	changed, err := c.store.ConditionalDisableRelease(writeCtx, id, originalPod)
	cancel()
	if err != nil {
		return result, err
	}
	if !changed {
		return result, apperr.ErrConflict
	}
	c.notifyPaseoStateChange()
	c.notifyWorkerReleased(id)
	result.Accepted = true
	scaled, err := c.stopReleased(context.WithoutCancel(ctx), worker)
	if err != nil && !scaled {
		result.Scale = "failed"
		return result, fmt.Errorf("release accepted; scale 0 failed: %w", err)
	}
	result.Scale = "requested"
	if err != nil {
		c.logger.Warn("disabled Worker release awaiting Pod exit", "container", id, "err", err)
	}
	return result, nil
}
