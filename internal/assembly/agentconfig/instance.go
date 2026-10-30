package agentconfig

import (
	"context"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/native/omp"
)

func (c *Application) VerifyAcceptedModels(ctx context.Context, id, expectedHash string) error {
	if c.omp == nil {
		return ErrSecretsUnavailable
	}
	exact, err := c.omp.ReadInstanceModels(ctx, id)
	if err != nil {
		return err
	}
	if HashOMPContent(exact) != expectedHash {
		return fmt.Errorf("%w: applied models Secret differs from the fixed snapshot", omp.ErrSecretConflict)
	}
	return nil
}

// PrepareInstance fixes the exact profile bytes before DB acceptance. The
// caller restores only if acceptance fails; accepted snapshots are never replayed.
func (c *Application) PrepareInstance(ctx context.Context, id, profileID string) (*AppliedOMPInput, func() error, error) {
	if c.omp == nil {
		return nil, nil, ErrSecretsUnavailable
	}
	snapshot, err := c.omp.Resolve(ctx, profileID)
	if err != nil {
		return nil, nil, err
	}
	previous, readErr := c.omp.ReadInstanceModels(ctx, id)
	exists := readErr == nil
	if readErr != nil && !errors.Is(readErr, omp.ErrSecretMissing) {
		return nil, nil, readErr
	}
	if err := c.omp.WriteInstanceModels(ctx, id, snapshot.RealModelsYAML); err != nil {
		return nil, nil, err
	}
	return appliedInputOf(snapshot), func() error { return c.RestoreOMPModels(ctx, id, previous, exists) }, nil
}
