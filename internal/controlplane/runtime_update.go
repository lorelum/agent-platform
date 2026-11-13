package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/omp"
	"strings"
)

// UpdateCombination serializes acceptance with lifecycle changes. Saved agents
// and accepted OMP content remain fixed; the reconciler completes replacement.
func (c *Creator) UpdateCombination(ctx context.Context, id, key string, revision int64, maintenance bool, ompConfigID string) (environment.Container, bool, error) {
	unlock := c.environment.Lock(id)
	defer unlock()
	return c.acceptResidentTarget(ctx, id, key, revision, maintenance, ompConfigID)
}

// acceptResidentTarget preserves the instance's saved agent set. An explicit
// ompConfigId adopts OMP for a Codex-only instance and fixes exact models.yml
// content; omitting it keeps the current snapshot. There is no removal or
// arbitrary switching API. A failed DB commit restores the previous Secret.
func (c *Creator) acceptResidentTarget(ctx context.Context, id, key string, revision int64, maintenance bool, ompConfigID string) (environment.Container, bool, error) {
	ompConfigID = strings.TrimSpace(ompConfigID)
	if accepted, replay, err := c.store.ReplayResidentUpdate(ctx, id, key, revision, maintenance, ompConfigID); err != nil || replay {
		return accepted, replay, err
	}
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return environment.Container{}, false, err
	}
	var refs environment.K8sRefs
	if container.K8sRefsJSON != "" {
		if err := json.Unmarshal([]byte(container.K8sRefsJSON), &refs); err != nil {
			return environment.Container{}, false, fmt.Errorf("resident facts missing: %w", apperr.ErrConflict)
		}
	}
	currentOMP := refs.Combination != nil && refs.Combination.Agents[omp.Framework].Repository != ""
	willHaveOMP := currentOMP || ompConfigID != ""
	if willHaveOMP && ompConfigID == "" {
		// Keeping the accepted snapshot requires its instance Secret to still be
		// the exact accepted bytes; a missing or edited Secret fails closed.
		applied, found, err := c.store.GetAppliedOMPConfig(ctx, id)
		if err != nil {
			return environment.Container{}, false, err
		}
		if !found {
			return environment.Container{}, false, fmt.Errorf("target includes OMP but no applied configuration; select ompConfigId: %w", apperr.ErrInvalid)
		}
		if err := c.agentconfig.VerifyAcceptedModels(ctx, id, applied.ModelsSHA256); err != nil {
			return environment.Container{}, false, err
		}
	}
	var appliedInput *agentconfig.AppliedOMPInput
	restore := func() error { return nil }
	if ompConfigID != "" {
		appliedInput, restore, err = c.agentconfig.PrepareInstance(ctx, id, ompConfigID)
		if err != nil {
			return environment.Container{}, false, err
		}
	}
	accepted, replay, err := c.store.AcceptResidentUpdate(ctx, id, key, revision, maintenance, appliedInput)
	if err != nil {
		err = errors.Join(err, restore())
		return environment.Container{}, replay, err
	}
	c.environment.AuditFor(ctx, "container.runtime-update.accepted", "container:"+id, map[string]any{"maintenance": maintenance, "replay": replay, "revision": accepted.DesiredRevision, "ompConfigId": ompConfigID})
	return accepted, replay, nil
}
