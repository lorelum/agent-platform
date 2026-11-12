package controlplane

import (
	"context"
	"encoding/json"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"github.com/lorelum/agent-platform/internal/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/assembly/skills"
	"github.com/lorelum/agent-platform/internal/environment"
)

// ContentFacts maps lifecycle facts into each capability's minimal admission view.
type ContentFacts struct{ Environment *environment.Service }

func (f ContentFacts) InvalidState() error { return environment.ErrInvalidState }
func (f ContentFacts) GetContentFacts(ctx context.Context, id string) (skills.ContentFacts, error) {
	c, err := f.Environment.Get(ctx, id)
	if err != nil {
		return skills.ContentFacts{}, err
	}
	var refs environment.K8sRefs
	valid := json.Unmarshal([]byte(c.K8sRefsJSON), &refs) == nil
	return skills.ContentFacts{Running: c.Status == "running", DesiredRevision: c.DesiredRevision, SharedContent: refs.VolumeClaims["worker-content"] != "", ContentPending: refs.WorkerContentPending, Valid: valid}, nil
}
func (f ContentFacts) GetInstructionFacts(ctx context.Context, id string) (instructions.ContentFacts, error) {
	c, err := f.Environment.Get(ctx, id)
	if err != nil {
		return instructions.ContentFacts{}, err
	}
	var refs environment.K8sRefs
	valid := json.Unmarshal([]byte(c.K8sRefsJSON), &refs) == nil
	var agents map[string]bool
	if valid && refs.Combination != nil {
		agents = make(map[string]bool, len(refs.Combination.Agents))
		for agent, image := range refs.Combination.Agents {
			agents[agent] = image.Repository != ""
		}
	}
	return instructions.ContentFacts{Running: c.Status == "running", DesiredRevision: c.DesiredRevision, Valid: valid, Agents: agents}, nil
}

func (f ContentFacts) LarkWorker(ctx context.Context, id string) (connections.LarkWorkerFacts, error) {
	c, err := f.Environment.Get(ctx, id)
	if err != nil {
		return connections.LarkWorkerFacts{}, err
	}
	var refs environment.K8sRefs
	if err = json.Unmarshal([]byte(c.K8sRefsJSON), &refs); err != nil {
		return connections.LarkWorkerFacts{}, err
	}
	return connections.LarkWorkerFacts{Running: c.Status == "running", Supported: refs.LarkDeliveryVersion == "1" && refs.Combination != nil && refs.Combination.LarkVersion == connections.LarkVersion && refs.VolumeClaims["worker-content"] != ""}, nil
}
