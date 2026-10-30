package resident

import (
	"context"
	"fmt"

	"github.com/lorelum/agent-platform/internal/githubconfig"
	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/storage"
)

type githubSupplyChecker interface {
	CheckGitHubSupply(context.Context, k8s.WorkerSpec) error
}

// SelectGitHubConfig admits a deliberate resource update, not an online switch.
// The existing reconciler finishes accepted supply changes after interruption.
func (c *Creator) SelectGitHubConfig(ctx context.Context, id, configID string, revision int64, maintenance bool) error {
	if !maintenance {
		return fmt.Errorf("confirm Pod interruption with maintenance=true: %w", storage.ErrInvalid)
	}
	unlock := c.ops.lock(id)
	defer unlock()
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return err
	}
	spec, err := c.workerSpec(ctx, container)
	if err != nil {
		return err
	}
	checker, ok := c.operator.(githubSupplyChecker)
	if !ok {
		return ErrOperatorUnavailable
	}
	if err = checker.CheckGitHubSupply(ctx, spec); err != nil {
		return err
	}
	if configID != "" {
		if c.github == nil {
			return githubconfig.ErrUnavailable
		}
		if _, err = c.github.Resolve(ctx, configID); err != nil {
			return err
		}
	}
	if err = c.store.SelectGitHubConfig(ctx, id, configID, revision); err != nil {
		return err
	}
	c.audit("container.github.accepted", "container:"+id, map[string]any{"githubConfigId": configID, "revision": revision + 1, "programsChanged": false})
	return nil
}
