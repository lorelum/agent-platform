package environment

import (
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/support/secretpolicy"
	"github.com/lorelum/agent-platform/internal/workercontract/residentagents"
)

func PrepareResidentUpdate(c Container, revision int64) (K8sRefs, []string, error) {
	if c.DesiredRevision != revision || (c.Status != "running" && c.Status != "released" && c.Status != "failed") {
		return K8sRefs{}, nil, fmt.Errorf("resident revision or status changed: %w", apperr.ErrConflict)
	}
	refs, err := ParseK8sRefs(c.K8sRefsJSON)
	if err != nil {
		return refs, nil, fmt.Errorf("resident facts missing: %w", apperr.ErrConflict)
	}
	if !refs.Complete || len(refs.VolumeClaims) == 0 || refs.IdentitySecret == "" {
		return refs, nil, fmt.Errorf("verified volume roles and identity required: %w", apperr.ErrConflict)
	}
	if err := ValidateStorageLayoutVersion(refs.StorageLayoutVersion); err != nil {
		return refs, nil, fmt.Errorf("%w: %w", err, apperr.ErrConflict)
	}
	if refs.Combination == nil {
		return refs, nil, fmt.Errorf("one-piece worker updates are no longer supported: %w", apperr.ErrConflict)
	}
	selected := make([]string, 0, len(refs.Combination.Agents))
	for name := range refs.Combination.Agents {
		selected = append(selected, name)
	}
	return refs, selected, nil
}

func ApplyResidentTarget(id string, refs K8sRefs, target ResidentCombination) K8sRefs {
	refs.Combination = &target
	if target.LarkVersion != "" {
		refs.LarkDeliveryVersion = "1"
	} else {
		refs.LarkDeliveryVersion = ""
	}
	if refs.VolumeClaims == nil {
		refs.VolumeClaims = map[string]string{}
	}
	if refs.VolumeClaims["worker-content"] == "" {
		refs.VolumeClaims["worker-content"] = id + "-worker-content"
		refs.WorkerContentPending = true
	}
	return refs
}

func CreationRefs(id string, target ResidentCombination, githubConfigID string, centralEnabled bool) (K8sRefs, error) {
	return CreationRefsWith(residentagents.Default(), id, target, githubConfigID, centralEnabled)
}

func CreationRefsWith(manifest residentagents.Manifest, id string, target ResidentCombination, githubConfigID string, centralEnabled bool) (K8sRefs, error) {
	if githubConfigID != "" && target.GHVersion != ManagedGHVersion {
		return K8sRefs{}, fmt.Errorf("complete candidate lacks managed gh; explicit complete update required: %w", apperr.ErrConflict)
	}
	claims := map[string]string{"workspace": id + "-workspace", "worker-content": id + "-worker-content"}
	layoutVersion := StorageLayoutLegacy
	if centralEnabled {
		layoutVersion = StorageLayoutV2
	} else {
		claims["paseo-home"] = id + "-paseo"
	}
	for _, agent := range manifest.Agents() {
		if _, ok := target.Agents[agent.ID]; ok && agent.StateVolume != nil {
			claims[agent.StateVolume.Role] = id + agent.StateVolume.ClaimSuffix
		}
	}
	refs := K8sRefs{
		Deployment:           id,
		Service:              id,
		ConfigMap:            id + "-config",
		VolumeClaims:         claims,
		IdentitySecret:       id + "-paseo-identity",
		Combination:          &target,
		SecretRefs:           []string{id + "-ipc"},
		Source:               "accepted",
		StorageLayoutVersion: layoutVersion,
	}
	if target.LarkVersion != "" {
		refs.LarkDeliveryVersion = "1"
	}
	return refs, nil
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
