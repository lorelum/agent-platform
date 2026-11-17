package controlplane

import (
	"context"
	"fmt"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/environment"
)

// UpdateCombination replays immutable accepted targets before querying releases.
// New acceptance changes images only; the creation-time agent set is fixed.
func (c *Creator) UpdateCombination(ctx context.Context, id, key string, revision int64, target environment.ResidentCombination) (environment.Container, bool, error) {
	if err := target.Validate(); err != nil {
		return environment.Container{}, false, fmt.Errorf("confirmed target invalid: %w", apperr.ErrInvalid)
	}
	unlock := c.environment.Lock(id)
	accepted, replay, err := c.store.ReplayResidentUpdate(ctx, id, key, revision, target)
	unlock()
	if err != nil || replay {
		return accepted, replay, err
	}
	release, err := c.resolveResidentRelease(ctx, "")
	if err != nil {
		return environment.Container{}, false, err
	}
	unlock = c.environment.Lock(id)
	defer unlock()
	return c.acceptResidentTarget(ctx, id, key, revision, target, release.Combination)
}

func (c *Creator) acceptResidentTarget(ctx context.Context, id, key string, revision int64, target, latest environment.ResidentCombination) (environment.Container, bool, error) {
	if accepted, replay, err := c.store.ReplayResidentUpdate(ctx, id, key, revision, target); err != nil || replay {
		return accepted, replay, err
	}
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return environment.Container{}, false, err
	}
	refs, selected, err := environment.PrepareResidentUpdate(container, revision)
	if err != nil {
		return environment.Container{}, false, err
	}
	projected, err := latest.ForAgents(selected)
	if err != nil {
		return environment.Container{}, false, err
	}
	if !environment.SameResidentCombination(projected, target) {
		return environment.Container{}, false, fmt.Errorf("publication target changed; check and confirm again: %w", apperr.ErrConflict)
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
