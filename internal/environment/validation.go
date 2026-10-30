package environment

import (
	"encoding/json"
	"fmt"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/secretpolicy"
)

// CapacityExcludedStatuses are resident states which do not reserve live capacity.
var CapacityExcludedStatuses = []string{"released", "deleting"}

func ValidateConnectionSelection(c Container, revision int64) error {
	if c.DesiredRevision != revision || (c.Status != "running" && c.Status != "released") {
		return fmt.Errorf("worker revision or status changed: %w", apperr.ErrConflict)
	}
	var refs K8sRefs
	if json.Unmarshal([]byte(c.K8sRefsJSON), &refs) != nil || refs.Combination == nil || refs.Combination.GHVersion != ManagedGHVersion {
		return fmt.Errorf("explicit complete combination update with managed gh required: %w", apperr.ErrConflict)
	}
	return nil
}

func PrepareResidentUpdate(c Container, revision int64, maintenance, adoptOMP bool) (K8sRefs, []string, error) {
	if c.DesiredRevision != revision || (c.Status != "running" && c.Status != "released" && c.Status != "failed") {
		return K8sRefs{}, nil, fmt.Errorf("resident revision or status changed: %w", apperr.ErrConflict)
	}
	var refs K8sRefs
	if err := json.Unmarshal([]byte(c.K8sRefsJSON), &refs); err != nil {
		return refs, nil, fmt.Errorf("resident facts missing: %w", apperr.ErrConflict)
	}
	if !refs.Complete || len(refs.VolumeClaims) == 0 || refs.IdentitySecret == "" {
		return refs, nil, fmt.Errorf("verified volume roles and identity required: %w", apperr.ErrConflict)
	}
	if refs.Combination == nil && (!maintenance || refs.LegacyFacts == nil) {
		return refs, nil, fmt.Errorf("legacy resident requires fact collection and explicit maintenance switch: %w", apperr.ErrConflict)
	}
	selected := []string{"codex"}
	if refs.Combination != nil {
		selected = selected[:0]
		for name := range refs.Combination.Agents {
			selected = append(selected, name)
		}
	}
	if adoptOMP {
		found := false
		for _, name := range selected {
			if name == "omp" {
				found = true
				break
			}
		}
		if !found {
			selected = append(selected, "omp")
		}
	}
	return refs, selected, nil
}

func ApplyResidentTarget(id string, refs K8sRefs, target ResidentCombination) K8sRefs {
	refs.Combination = &target
	if refs.VolumeClaims == nil {
		refs.VolumeClaims = map[string]string{}
	}
	if _, ok := target.Agents["omp"]; ok && refs.VolumeClaims["omp-state"] == "" {
		refs.VolumeClaims["omp-state"] = id + "-omp-state"
	}
	if refs.VolumeClaims["worker-content"] == "" {
		refs.VolumeClaims["worker-content"] = id + "-worker-content"
		refs.WorkerContentPending = true
	}
	return refs
}

func CreationRefs(id string, target ResidentCombination, githubConfigID string) (K8sRefs, error) {
	if githubConfigID != "" && target.GHVersion != ManagedGHVersion {
		return K8sRefs{}, fmt.Errorf("complete candidate lacks managed gh; explicit complete update required: %w", apperr.ErrConflict)
	}
	claims := map[string]string{"workspace": id + "-workspace", "paseo-home": id + "-paseo", "worker-content": id + "-worker-content"}
	if _, ok := target.Agents["codex"]; ok {
		claims["codex-home"] = id + "-codex"
	}
	if _, ok := target.Agents["omp"]; ok {
		claims["omp-state"] = id + "-omp-state"
	}
	return K8sRefs{Deployment: id, Service: id, ConfigMap: id + "-config", VolumeClaims: claims, IdentitySecret: id + "-paseo-identity", Combination: &target, SecretRefs: []string{id + "-ipc"}, Source: "accepted"}, nil
}

const (
	StatusCreating = "creating"
	StatusRunning  = "running"
	StatusReleased = "released"
	StatusDeleting = "deleting"
	StatusFailed   = "failed"
)

func PrepareContainer(c *Container, creating bool) error {
	if c.Status == "" {
		c.Status = StatusCreating
	}
	if creating {
		if c.Status != StatusCreating {
			return fmt.Errorf("storage: create container status must be creating")
		}
	} else {
		if err := ValidateContainerStatus(c.Status); err != nil {
			return err
		}
		if c.Status == StatusFailed && c.FailureReason == "" {
			c.FailureReason = FailureReasonProvisionFailed
		}
	}
	if err := ValidateFailureReason(c.Status, c.FailureReason); err != nil {
		return err
	}
	if err := ValidateResourcesJSON(c.ResourcesJSON); err != nil {
		return err
	}
	if err := secretpolicy.ValidateJSONContent([]byte(c.ConfigJSON)); err != nil {
		return fmt.Errorf("validate container config: %w", err)
	}
	if !creating {
		if err := secretpolicy.ValidateJSONContent([]byte(c.K8sRefsJSON)); err != nil {
			return fmt.Errorf("validate k8s refs: %w", err)
		}
	}
	return nil
}
