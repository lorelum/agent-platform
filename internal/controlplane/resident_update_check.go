package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/environment"
	workerimage "github.com/lorelum/agent-platform/internal/image"
	"github.com/lorelum/agent-platform/internal/native/paseo"
)

type ResidentUpdateCheck struct {
	Revision            int64                            `json:"revision"`
	Status              string                           `json:"status"`
	MaintenanceRequired bool                             `json:"maintenanceRequired"`
	Target              environment.ResidentCombination  `json:"target"`
	RollbackTarget      *environment.ResidentCombination `json:"rollbackTarget,omitempty"`
	SwitchTarget        *environment.ResidentCombination `json:"switchTarget,omitempty"`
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
	if refs.UnsupportedPaseoMode() {
		return ResidentUpdateCheck{}, fmt.Errorf("unsupported Paseo mode; restore standalone under the legacy control plane: %w", apperr.ErrConflict)
	}
	if refs.Combination == nil {
		return ResidentUpdateCheck{}, fmt.Errorf("one-piece worker updates are no longer supported: %w", apperr.ErrConflict)
	}
	result := ResidentUpdateCheck{
		Revision: container.DesiredRevision, Status: "no_update", Target: *refs.Combination,
		MaintenanceRequired: !refs.Complete || len(refs.VolumeClaims) == 0 || refs.IdentitySecret == "",
	}
	if rollback := refs.StandaloneRollbackTarget(); rollback != nil && !losesResidentCapabilities(*refs.Combination, *rollback) {
		result.RollbackTarget = rollback
	}
	candidate, err := c.store.GetResidentCandidate(ctx)
	if err != nil {
		if errors.Is(err, workerimage.ErrFrameworkImageUnavailable) {
			return result, nil
		}
		return ResidentUpdateCheck{}, err
	}
	selected := make([]string, 0, len(refs.Combination.Agents))
	for name := range refs.Combination.Agents {
		selected = append(selected, name)
	}
	target, err := candidate.ForAgents(selected)
	if errors.Is(err, workerimage.ErrFrameworkImageUnavailable) {
		return result, nil
	}
	if err != nil {
		return ResidentUpdateCheck{}, err
	}
	if refs.Combination.PaseoLinkVersion != target.PaseoLinkVersion {
		if c.paseoLink != nil && container.Status == environment.StatusRunning && residentTargetCapabilities(refs, target, "switch") == nil {
			result.SwitchTarget = &target
		}
		return result, nil
	}
	if err := residentTargetCapabilities(refs, target, "update"); err != nil {
		return ResidentUpdateCheck{}, err
	}
	result.Status, result.Target = "available", target
	// Missing or additional capability declarations are not different images.
	// A declaration cannot repair an already published artifact retroactively.
	if environment.SameResidentImages(*refs.Combination, target) && refs.Combination.PaseoLinkVersion == target.PaseoLinkVersion {
		result.Status = "no_update"
	}
	return result, nil
}

func residentTargetCapabilities(refs environment.K8sRefs, target environment.ResidentCombination, action string) error {
	current := refs.Combination
	rollback := refs.StandaloneRollbackTarget()
	switch action {
	case "update":
		if current.PaseoLinkVersion != target.PaseoLinkVersion {
			return fmt.Errorf("Paseo mode changes require separate confirmation: %w", apperr.ErrConflict)
		}
	case "switch":
		if current.PaseoLinkVersion != "" || target.PaseoLinkVersion != paseo.RemoteLinkVersion {
			return fmt.Errorf("Paseo switch requires standalone and a remote-v1 target: %w", apperr.ErrConflict)
		}
	case "rollback":
		if rollback == nil || !environment.SameResidentCombination(*rollback, target) {
			return fmt.Errorf("confirmed target must match the saved standalone rollback: %w", apperr.ErrConflict)
		}
	default:
		return fmt.Errorf("unknown resident update action: %w", apperr.ErrInvalid)
	}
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
