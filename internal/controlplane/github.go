package controlplane

import (
	"context"
	"fmt"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
)

// SelectGitHubConfig admits a deliberate resource update, not an online switch.
// The existing reconciler finishes accepted supply changes after interruption.
func (c *Creator) SelectGitHubConfig(ctx context.Context, id, configID string, revision int64, maintenance bool) error {
	if !maintenance {
		return fmt.Errorf("confirm Pod interruption with maintenance=true: %w", apperr.ErrInvalid)
	}
	unlock := c.environment.Lock(id)
	defer unlock()
	container, err := c.environment.Get(ctx, id)
	if err != nil {
		return err
	}
	if err = c.environment.CheckGitHubSupply(ctx, container); err != nil {
		return err
	}
	if configID != "" {
		if c.github == nil {
			return connections.ErrUnavailable
		}
		if _, err = c.github.Resolve(ctx, configID); err != nil {
			return err
		}
	}
	if err = c.store.SelectGitHubConfig(ctx, id, configID, revision); err != nil {
		return err
	}
	c.environment.Audit("container.github.accepted", "container:"+id, map[string]any{"githubConfigId": configID, "revision": revision + 1, "programsChanged": false})
	return nil
}
