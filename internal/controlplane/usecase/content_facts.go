package usecase

import (
	"context"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
)

// ContentFacts maps lifecycle facts into each capability's minimal admission view.
type ContentFacts struct{ Environment *environment.Service }

func (f ContentFacts) InvalidState() error { return environment.ErrInvalidState }
func (f ContentFacts) GetContentFacts(ctx context.Context, id string) (skills.ContentFacts, error) {
	c, err := f.Environment.Get(ctx, id)
	if err != nil {
		return skills.ContentFacts{}, err
	}
	refs, err := environment.ParseK8sRefs(c.K8sRefsJSON)
	return skills.ContentFacts{Running: c.Status == "running", DesiredRevision: c.DesiredRevision, SharedContent: refs.VolumeClaims["worker-content"] != "", ContentPending: refs.WorkerContentPending, Valid: err == nil}, nil
}
func (f ContentFacts) GetInstructionFacts(ctx context.Context, id string) (instructions.ContentFacts, error) {
	c, err := f.Environment.Get(ctx, id)
	if err != nil {
		return instructions.ContentFacts{}, err
	}
	refs, err := environment.ParseK8sRefs(c.K8sRefsJSON)
	var agents map[string]bool
	if err == nil && refs.Combination != nil {
		agents = make(map[string]bool, len(refs.Combination.Agents))
		for agent, image := range refs.Combination.Agents {
			agents[agent] = image.Repository != ""
		}
	}
	return instructions.ContentFacts{Running: c.Status == "running", DesiredRevision: c.DesiredRevision, Valid: err == nil, Agents: agents}, nil
}

func (f ContentFacts) LarkWorker(ctx context.Context, id string) (connections.LarkWorkerFacts, error) {
	c, err := f.Environment.Get(ctx, id)
	if err != nil {
		return connections.LarkWorkerFacts{}, err
	}
	refs, err := environment.ParseK8sRefs(c.K8sRefsJSON)
	if err != nil {
		return connections.LarkWorkerFacts{}, err
	}
	return connections.LarkWorkerFacts{Running: c.Status == "running", Supported: refs.LarkDeliveryVersion == "1" && refs.Combination != nil && refs.Combination.LarkVersion == connections.LarkVersion && refs.VolumeClaims["worker-content"] != ""}, nil
}
