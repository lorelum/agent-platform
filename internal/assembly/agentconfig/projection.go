package agentconfig

import (
	"context"
	"fmt"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/environment"
)

// OMPProjection reads the accepted instance snapshot, never the mutable profile.
func (c *Application) OMPProjection(ctx context.Context, id string) (*environment.OMPProjection, error) {
	applied, found, err := c.store.GetAppliedOMPConfig(ctx, id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w: target includes OMP but no applied configuration snapshot exists", apperr.ErrConflict)
	}
	return &environment.OMPProjection{ConfigYAML: applied.ConfigYAML, ConfigSHA256: applied.ConfigSHA256, ModelsSHA256: applied.ModelsSHA256}, nil
}
