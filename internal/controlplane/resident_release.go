package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/environment"
)

var ErrReleaseUnavailable = errors.New("release check unavailable")

func (c *Creator) SetResidentReleaseSource(read func(context.Context) (environment.ResidentRelease, error)) {
	c.residentRelease = read
}

type ResidentUpdateCheck struct {
	Revision            int64                           `json:"revision"`
	Status              string                          `json:"status"`
	MaintenanceRequired bool                            `json:"maintenanceRequired"`
	Release             environment.ResidentRelease     `json:"release"`
	Target              environment.ResidentCombination `json:"target"`
}

func (c *Creator) latestResidentRelease(ctx context.Context) (environment.ResidentRelease, error) {
	if c.residentRelease == nil {
		return environment.ResidentRelease{}, fmt.Errorf("dedicated release credential is not configured: %w", ErrReleaseUnavailable)
	}
	release, err := c.residentRelease(ctx)
	if err != nil {
		return release, fmt.Errorf("%w: %w", ErrReleaseUnavailable, err)
	}
	return release, nil
}

func (c *Creator) CheckResidentUpdate(ctx context.Context, id string) (ResidentUpdateCheck, error) {
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return ResidentUpdateCheck{}, err
	}
	release, err := c.latestResidentRelease(ctx)
	if err != nil {
		return ResidentUpdateCheck{}, err
	}
	var refs environment.K8sRefs
	if container.K8sRefsJSON != "" && json.Unmarshal([]byte(container.K8sRefsJSON), &refs) != nil {
		return ResidentUpdateCheck{}, fmt.Errorf("resident facts invalid; maintenance required: %w", apperr.ErrConflict)
	}
	selected := []string{"codex"}
	if refs.Combination != nil {
		selected = selected[:0]
		for name := range refs.Combination.Agents {
			selected = append(selected, name)
		}
	}
	target, err := release.Combination.ForAgents(selected)
	if err != nil {
		return ResidentUpdateCheck{}, err
	}
	if err := residentTargetCapabilities(refs.Combination, target); err != nil {
		return ResidentUpdateCheck{}, err
	}
	result := ResidentUpdateCheck{Revision: container.DesiredRevision, Status: "available", Release: release, Target: target, MaintenanceRequired: refs.Combination == nil || !refs.Complete || len(refs.VolumeClaims) == 0 || refs.IdentitySecret == ""}
	// Missing or additional capability declarations are not different images.
	// A declaration cannot repair an already published artifact retroactively.
	if refs.Combination != nil && environment.SameResidentImages(*refs.Combination, target) {
		result.Status = "no_update"
	}
	return result, nil
}

func residentTargetCapabilities(current *environment.ResidentCombination, target environment.ResidentCombination) error {
	if current != nil && ((current.MCPVersion != "" && current.MCPVersion != target.MCPVersion) || (current.GHVersion != "" && current.GHVersion != target.GHVersion) || (current.LarkVersion != "" && current.LarkVersion != target.LarkVersion)) {
		return fmt.Errorf("latest publication lacks accepted capability evidence; maintenance required, not an automatic downgrade: %w", apperr.ErrConflict)
	}
	return nil
}
