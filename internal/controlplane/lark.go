package controlplane

import (
	"context"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"github.com/lorelum/agent-platform/internal/environment"
)

type LarkSelectionStore interface {
	AcceptLarkSelection(context.Context, string, string, int64, bool) (environment.Container, error)
}
type LarkApplication struct {
	Configs     *connections.LarkService
	Store       LarkSelectionStore
	Environment *environment.Service
}

func (c *Creator) SetLarkService(s *connections.LarkService) { c.lark = s }
func (a *LarkApplication) Select(ctx context.Context, id, configID string, revision int64, maintenance bool) (environment.Container, error) {
	unlock, err := a.Environment.WaitLock(ctx, id)
	if err != nil {
		return environment.Container{}, err
	}
	defer unlock()
	if configID != "" {
		if _, err := a.Configs.Resolve(ctx, configID); err != nil {
			return environment.Container{}, err
		}
	}
	c, err := a.Store.AcceptLarkSelection(ctx, id, configID, revision, maintenance)
	if err == nil {
		a.Environment.Audit("container.lark.accepted", "container:"+id, map[string]any{"configId": configID, "revision": c.DesiredRevision, "maintenance": maintenance})
	}
	return c, err
}
