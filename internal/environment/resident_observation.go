package environment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lorelum/agent-platform/internal/apperr"
)

type ResidentPod struct {
	UID         string            `json:"uid"`
	Name        string            `json:"name"`
	Images      map[string]string `json:"images"`
	Ready       bool              `json:"ready"`
	Target      bool              `json:"target"`
	Initialized bool              `json:"initialized"`
	Terminating bool              `json:"terminating"`
	Failure     string            `json:"failure,omitempty"`
}

type ResidentObservation struct {
	Revision        int64         `json:"revision"`
	State           string        `json:"state"`
	Reason          string        `json:"reason,omitempty"`
	TemplateMatches bool          `json:"templateMatches"`
	DesiredReplicas int32         `json:"desiredReplicas"`
	Pods            []ResidentPod `json:"pods"`
	RuntimeMatches  bool          `json:"runtimeMatches"`
	ReadyPods       int           `json:"readyPods"`
	BridgeTargetUID string        `json:"-"`
}

type residentObserver interface {
	ObserveResident(context.Context, string, ObjectRefs, *ResidentCombination, *BridgeWorker) (ResidentObservation, error)
}

// ObserveResident reads resource facts without invoking readiness waits, token
// creation, Attach, or reconciliation. IPC health only proves the matching Pod.
func (c *Service) ObserveResident(ctx context.Context, id, runtimePodUID string, runtimeHealthy bool) (ResidentObservation, error) {
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return ResidentObservation{}, err
	}
	var refs K8sRefs
	if json.Unmarshal([]byte(container.K8sRefsJSON), &refs) != nil || refs.Deployment == "" {
		return ResidentObservation{}, fmt.Errorf("resident references unavailable; maintenance required: %w", apperr.ErrConflict)
	}
	source, ok := c.operator.(residentObserver)
	if !ok {
		return ResidentObservation{}, ErrOperatorUnavailable
	}
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var bridge *BridgeWorker
	if refs.Combination != nil && container.Status != "released" && container.Status != "failed" {
		bridge, err = c.resolveBridge(id, *refs.Combination)
		if err != nil {
			return ResidentObservation{}, err
		}
	}
	observation, err := source.ObserveResident(bounded, id, refsFromStoredOrID(container, c.namespace()), refs.Combination, bridge)
	if err != nil {
		if container.Status != "creating" || refs.Combination == nil || !errors.Is(err, ErrObjectNotFound) {
			return observation, err
		}
		// The accepted target is durable before its Deployment exists.
		observation = ResidentObservation{Pods: []ResidentPod{}}
	}
	latest, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return observation, err
	}
	if latest.DesiredRevision != container.DesiredRevision || latest.K8sRefsJSON != container.K8sRefsJSON || latest.Status != container.Status {
		return observation, fmt.Errorf("resident changed during observation: %w", apperr.ErrConflict)
	}
	observation.Revision = container.DesiredRevision
	if observation.State != "failed" {
		observation.State = "accepted"
		if observation.TemplateMatches {
			observation.State = "updating"
		}
	}
	for _, pod := range observation.Pods {
		if pod.Ready && !pod.Terminating {
			observation.ReadyPods++
		}
		if pod.Target && pod.Failure != "" {
			observation.State, observation.Reason = "failed", pod.Failure
		}
		if pod.Target && pod.Initialized && pod.Ready && !pod.Terminating && runtimeHealthy && runtimePodUID != "" && runtimePodUID == pod.UID {
			observation.RuntimeMatches = true
		}
	}
	if observation.TemplateMatches && observation.RuntimeMatches {
		if bridge == nil || observation.BridgeTargetUID == runtimePodUID {
			observation.State, observation.Reason = "complete", ""
		} else if observation.State != "failed" {
			observation.Reason = "bridge_target_pending"
		}
	}
	if refs.Combination == nil {
		observation.State, observation.Reason = "maintenance_required", "legacy_layout"
	}
	if container.Status == "failed" {
		observation.State, observation.Reason = "failed", container.FailureReason
	}
	if container.Status == "released" {
		observation.State, observation.Reason = "released", "target_saved_not_runtime_verified"
		if len(observation.Pods) > 0 || observation.DesiredReplicas != 0 {
			observation.Reason = "scale_down_not_observed"
		}
	}
	return observation, nil
}
