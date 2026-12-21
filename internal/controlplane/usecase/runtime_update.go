package usecase

import (
	"context"
	"fmt"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

const (
	RejectIfBusy = "reject_if_busy"
	ForceUpdate  = "force"
)

type ResidentUpdate struct {
	Key      string
	Revision int64
	Target   environment.ResidentCombination
	Mode     string
}

// UpdateCombination preserves the creation-time agent set.
func (c *Creator) UpdateCombination(ctx context.Context, id string, req ResidentUpdate) (environment.Container, bool, error) {
	target := req.Target
	if req.Mode == "" {
		req.Mode = RejectIfBusy
	}
	if req.Mode != RejectIfBusy && req.Mode != ForceUpdate {
		return environment.Container{}, false, fmt.Errorf("invalid update mode: %w", apperr.ErrInvalid)
	}
	if err := target.Validate(); err != nil {
		return environment.Container{}, false, fmt.Errorf("confirmed target invalid: %w", apperr.ErrInvalid)
	}
	unlock := c.environment.Lock(id)
	defer unlock()
	if accepted, replay, err := c.store.ReplayResidentUpdate(ctx, id, req); err != nil || replay {
		return accepted, replay, err
	}
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return environment.Container{}, false, err
	}
	refs, _, err := environment.PrepareResidentUpdate(container, req.Revision)
	if err != nil {
		return environment.Container{}, false, err
	}
	if err := refs.ValidateStorageLayout(c.paseoExposureEnabled); err != nil {
		return environment.Container{}, false, fmt.Errorf("%w: %w", err, apperr.ErrConflict)
	}
	if err := target.ValidateBridgeMode(c.paseoExposureEnabled); err != nil {
		return environment.Container{}, false, err
	}
	if err := residentTargetCapabilities(refs.Combination, target); err != nil {
		return environment.Container{}, false, err
	}
	if _, hasOMP := refs.Combination.Agents["omp"]; hasOMP {
		applied, found, err := c.store.GetAppliedOMPConfig(ctx, id)
		if err != nil {
			return environment.Container{}, false, err
		}
		if !found {
			return environment.Container{}, false, fmt.Errorf("accepted OMP configuration missing: %w", apperr.ErrConflict)
		}
		if err := c.agentconfig.VerifyAcceptedModels(ctx, id, applied.ModelsSHA256); err != nil {
			return environment.Container{}, false, err
		}
	}
	if container.Status == environment.StatusReleased {
		observed, err := c.environment.ObserveResident(ctx, id, "", false)
		if releaseDrain(observed, err, req.Revision) != "drained" {
			return environment.Container{}, false, fmt.Errorf("无法确认实例已完全停止，请刷新后重试: %w", apperr.ErrConflict)
		}
	}
	if err := c.environment.VerifyResidentResources(ctx, container, refs); err != nil {
		return environment.Container{}, false, err
	}
	accepted, replay, err := c.store.AcceptResidentUpdate(ctx, id, req, container.Status)
	if err != nil {
		return environment.Container{}, replay, err
	}
	if !replay {
		c.environment.AuditFor(ctx, "container.runtime-update.accepted", "container:"+id, map[string]any{"mode": req.Mode, "revision": accepted.DesiredRevision})
	}
	return accepted, replay, nil
}
