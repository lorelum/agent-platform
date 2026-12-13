package usecase

import (
	"context"

	"github.com/lorelum/agent-platform/internal/controlplane/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
)

func (f ContentFacts) WaitLock(ctx context.Context, id string) (func(), error) {
	return f.Environment.WaitLock(ctx, id)
}
func (f ContentFacts) MCPFacts(ctx context.Context, id string) (mcp.Facts, error) {
	container, err := f.Environment.Get(ctx, id)
	if err != nil {
		return mcp.Facts{}, err
	}
	refs, err := environment.ParseK8sRefs(container.K8sRefsJSON)
	if err != nil {
		return mcp.Facts{}, environment.ErrInvalidState
	}
	agents := map[string]bool{}
	if refs.Combination != nil {
		for agent, asset := range refs.Combination.Agents {
			agents[agent] = asset.Repository != ""
		}
	}
	return mcp.Facts{Running: container.Status == "running", Revision: container.DesiredRevision, Agents: agents, ExtendedPluginInstall: refs.Combination != nil && refs.Combination.PluginInstallVersion == "2"}, nil
}
func (f ContentFacts) ProjectMCP(ctx context.Context, id string) error {
	container, err := f.Environment.Get(ctx, id)
	if err != nil {
		return err
	}
	_, err = f.Environment.ReconcileConfig(ctx, container, false)
	return err
}
