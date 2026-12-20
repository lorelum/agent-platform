package usecase

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

type ResidentImageChange struct {
	Component string `json:"component"`
	From      string `json:"from"`
	To        string `json:"to"`
}

type ResidentPreflight struct {
	ImageChanges     []ResidentImageChange `json:"imageChanges"`
	PodReplacement   *bool                 `json:"podReplacement"`
	ReleaseDrain     string                `json:"releaseDrain"`
	ActiveCustomRuns int                   `json:"activeCustomRuns"`
	NativeWork       string                `json:"nativeWork"`
}

type ResidentUpdateCheck struct {
	Revision            int64                           `json:"revision"`
	Status              string                          `json:"status"`
	MaintenanceRequired bool                            `json:"maintenanceRequired"`
	Target              environment.ResidentCombination `json:"target"`
	Preflight           ResidentPreflight               `json:"preflight"`
}

func (c *Creator) CheckResidentUpdate(ctx context.Context, id string) (ResidentUpdateCheck, error) {
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return ResidentUpdateCheck{}, err
	}
	var refs environment.K8sRefs
	if container.K8sRefsJSON != "" {
		refs, err = environment.ParseK8sRefs(container.K8sRefsJSON)
		if err != nil {
			return ResidentUpdateCheck{}, fmt.Errorf("resident facts invalid; maintenance required: %w", apperr.ErrConflict)
		}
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
	if err := refs.ValidateStorageLayout(c.paseoExposureEnabled); err != nil {
		return ResidentUpdateCheck{}, fmt.Errorf("%w: %w", err, apperr.ErrConflict)
	}
	if err := target.ValidateBridgeMode(c.paseoExposureEnabled); err != nil {
		return ResidentUpdateCheck{}, err
	}
	if err := residentTargetCapabilities(refs.Combination, target); err != nil {
		return ResidentUpdateCheck{}, err
	}
	result := ResidentUpdateCheck{Revision: container.DesiredRevision, Status: "available", Target: target, MaintenanceRequired: !refs.Complete || len(refs.VolumeClaims) == 0 || refs.IdentitySecret == ""}
	// Missing or additional capability declarations are not different images.
	// A declaration cannot repair an already published artifact retroactively.
	if environment.SameResidentImages(*refs.Combination, target) {
		result.Status = "no_update"
	}
	p := &result.Preflight
	p.NativeWork = "unobserved"
	p.ReleaseDrain = "not_applicable"
	p.ActiveCustomRuns, err = c.store.ActiveResidentRuns(ctx, id)
	if err != nil {
		return ResidentUpdateCheck{}, err
	}
	p.ImageChanges = []ResidentImageChange{}
	addChange := func(name string, from, to environment.ResidentImage) {
		if from != to {
			p.ImageChanges = append(p.ImageChanges, ResidentImageChange{name, from.Reference(), to.Reference()})
		}
	}
	addChange("base", refs.Combination.Base, target.Base)
	for _, name := range slices.Sorted(maps.Keys(target.Agents)) {
		addChange(name, refs.Combination.Agents[name], target.Agents[name])
	}
	observed, observeErr := c.environment.ObserveResident(ctx, id, "", false)
	if container.Status == environment.StatusReleased {
		p.ReleaseDrain = releaseDrain(observed, observeErr, result.Revision)
	}
	if observeErr == nil && observed.Revision == result.Revision && p.ReleaseDrain != "unknown" {
		replace := len(observed.Pods) > 0 && container.Status != environment.StatusReleased &&
			(result.Status == "available" || container.Status == environment.StatusFailed && !observed.TemplateMatches)
		p.PodReplacement = &replace
	}
	return result, nil
}

func releaseDrain(observed environment.ResidentObservation, err error, revision int64) string {
	if err != nil || observed.State != "released" || observed.Revision != revision {
		return "unknown"
	}
	if observed.DesiredReplicas != 0 || len(observed.Pods) != 0 {
		return "pending"
	}
	return "drained"
}

func residentTargetCapabilities(current *environment.ResidentCombination, target environment.ResidentCombination) error {
	if current != nil && ((current.MCPVersion != "" && current.MCPVersion != target.MCPVersion) || (current.GHVersion != "" && current.GHVersion != target.GHVersion) || (current.LarkVersion != "" && current.LarkVersion != target.LarkVersion) || (current.PluginInstallVersion == "2" && target.PluginInstallVersion != "2")) {
		return fmt.Errorf("registered candidate lacks accepted capability evidence; maintenance required, not an automatic downgrade: %w", apperr.ErrConflict)
	}
	return nil
}
