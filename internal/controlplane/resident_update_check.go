package controlplane

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/environment"
)

type ResidentUpdateCheck struct {
	Revision            int64                            `json:"revision"`
	Status              string                           `json:"status"`
	MaintenanceRequired bool                             `json:"maintenanceRequired"`
	Target              environment.ResidentCombination  `json:"target"`
	RollbackTarget      *environment.ResidentCombination `json:"rollbackTarget,omitempty"`
}

func (c *Creator) CheckResidentUpdate(ctx context.Context, id string) (ResidentUpdateCheck, error) {
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return ResidentUpdateCheck{}, err
	}
	var refs environment.K8sRefs
	if container.K8sRefsJSON != "" && json.Unmarshal([]byte(container.K8sRefsJSON), &refs) != nil {
		return ResidentUpdateCheck{}, fmt.Errorf("resident facts invalid; maintenance required: %w", apperr.ErrConflict)
	}
	if refs.Combination == nil {
		return ResidentUpdateCheck{}, fmt.Errorf("one-piece worker updates are no longer supported: %w", apperr.ErrConflict)
	}
	candidate, err := c.store.GetResidentCandidate(ctx)
	if err != nil {
		return ResidentUpdateCheck{}, err
	}
	selected := make([]string, 0, len(refs.Combination.Agents))
	for name := range refs.Combination.Agents {
		selected = append(selected, name)
	}
	target, err := candidate.ForAgents(selected)
	if err != nil {
		return ResidentUpdateCheck{}, err
	}
	if err := residentTargetCapabilities(refs.Combination, target); err != nil {
		return ResidentUpdateCheck{}, err
	}
	result := ResidentUpdateCheck{Revision: container.DesiredRevision, Status: "available", Target: target, MaintenanceRequired: !refs.Complete || len(refs.VolumeClaims) == 0 || refs.IdentitySecret == ""}
	if refs.Combination.PaseoLinkVersion != "" && refs.PaseoLegacyTarget != nil {
		result.RollbackTarget = refs.PaseoLegacyTarget
	}
	// Missing or additional capability declarations are not different images.
	// A declaration cannot repair an already published artifact retroactively.
	if environment.SameResidentImages(*refs.Combination, target) && refs.Combination.PaseoLinkVersion == target.PaseoLinkVersion {
		result.Status = "no_update"
	}
	return result, nil
}

func residentTargetCapabilities(current *environment.ResidentCombination, target environment.ResidentCombination) error {
	if losesResidentCapabilities(*current, target) {
		return fmt.Errorf("registered candidate lacks accepted capability evidence; maintenance required, not an automatic downgrade: %w", apperr.ErrConflict)
	}
	if current.PaseoLinkVersion == "" && target.PaseoLinkVersion != "" && losesResidentCapabilities(target, *current) {
		return fmt.Errorf("central Paseo cutover needs a rollback-compatible standalone combination; update standalone first: %w", apperr.ErrConflict)
	}
	return nil
}

func losesResidentCapabilities(current, target environment.ResidentCombination) bool {
	return (current.MCPVersion != "" && current.MCPVersion != target.MCPVersion) ||
		(current.GHVersion != "" && current.GHVersion != target.GHVersion) ||
		(current.LarkVersion != "" && current.LarkVersion != target.LarkVersion) ||
		(current.PluginInstallVersion == "2" && target.PluginInstallVersion != "2")
}
