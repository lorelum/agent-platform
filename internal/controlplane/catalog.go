package controlplane

import (
	"context"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
)

func (c *Creator) ActivateCatalogProfile(ctx context.Context, id, profile, operation string) error {
	return c.agentconfig.ActivateCatalogProfile(ctx, id, profile, operation)
}
func (c *Creator) ApplyOMPConfig(ctx context.Context, id, profile, operation string) (agentconfig.AppliedOMPConfig, error) {
	return c.agentconfig.ApplyOMPConfig(ctx, id, profile, operation)
}
