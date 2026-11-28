package environment

import (
	"context"
	"encoding/json"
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
	IP          string            `json:"-"`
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
}

type residentObserver interface {
	ObserveResident(context.Context, string, ObjectRefs, *ResidentCombination, string) (ResidentObservation, error)
}

// CurrentPod returns the unique initialized writer for the accepted target.
// A terminating Pod counts: no next route until the prior writer is gone.
func (o ResidentObservation) CurrentPod() (ResidentPod, bool) {
	if !o.TemplateMatches || o.DesiredReplicas != 1 || len(o.Pods) != 1 || o.State == "failed" {
		return ResidentPod{}, false
	}
	pod := o.Pods[0]
	return pod, pod.UID != "" && pod.Target && pod.Ready && pod.Initialized && !pod.Terminating && pod.Failure == ""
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
	if refs.UnsupportedPaseoMode() {
		return ResidentObservation{Revision: container.DesiredRevision, State: "maintenance_required", Reason: "unsupported_paseo_mode", Pods: []ResidentPod{}}, nil
	}
	source, ok := c.operator.(residentObserver)
	if !ok {
		return ResidentObservation{}, ErrOperatorUnavailable
	}
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	observation, err := source.ObserveResident(bounded, id, ObjectRefs{Namespace: c.namespace(), ContainerID: id, Deployment: refs.Deployment, Service: refs.Service}, refs.Combination, refs.PaseoServerID)
	if err != nil {
		return observation, err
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
	if _, ok := observation.CurrentPod(); ok && observation.RuntimeMatches {
		observation.State, observation.Reason = "complete", ""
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
