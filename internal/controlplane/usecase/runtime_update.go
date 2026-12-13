package usecase

import (
	"context"
	"fmt"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

// UpdateCombination preserves the creation-time agent set.
func (c *Creator) UpdateCombination(ctx context.Context, id, key string, revision int64, target environment.ResidentCombination) (environment.Container, bool, error) {
	if err := target.Validate(); err != nil {
		return environment.Container{}, false, fmt.Errorf("confirmed target invalid: %w", apperr.ErrInvalid)
	}
	unlock := c.environment.Lock(id)
	defer unlock()
	if accepted, replay, err := c.store.ReplayResidentUpdate(ctx, id, key, revision, target); err != nil || replay {
		return accepted, replay, err
	}
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return environment.Container{}, false, err
	}
	refs, _, err := environment.PrepareResidentUpdate(container, revision)
	if err != nil {
		return environment.Container{}, false, err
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
	accepted, replay, err := c.store.AcceptResidentUpdate(ctx, id, key, revision, target)
	if err != nil {
		return environment.Container{}, replay, err
	}
	c.environment.AuditFor(ctx, "container.runtime-update.accepted", "container:"+id, map[string]any{"replay": replay, "revision": accepted.DesiredRevision})
	return accepted, replay, nil
}
