package runworker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/lorelum/agent-platform/internal/agentrun"
	"github.com/lorelum/agent-platform/internal/environment"
)

func (w *Workers) ReleasePod(ctx context.Context, worker environment.Container) (string, error) {
	var refs environment.K8sRefs
	if err := json.Unmarshal([]byte(worker.K8sRefsJSON), &refs); err != nil || refs.Combination == nil {
		return "", nil // not a resident Run target
	}
	if _, omp := refs.Combination.Agents["omp"]; !omp {
		return "", nil
	}
	obs, err := w.cluster.AgentRunPods(ctx, worker.ID, refs)
	if err != nil {
		return "", err
	}
	if len(obs.Pods) == 1 {
		return obs.Pods[0].UID, nil
	}
	return "", nil
}

func (w *Workers) ReleasedPodsExited(ctx context.Context, worker environment.Container) (bool, error) {
	var refs environment.K8sRefs
	if err := json.Unmarshal([]byte(worker.K8sRefsJSON), &refs); err != nil {
		return false, fmt.Errorf("decode released Worker refs: %w", err)
	}
	obs, err := w.cluster.AgentRunPods(ctx, worker.ID, refs)
	return err == nil && obs.DesiredReplicas == 0 && len(obs.Pods) == 0, err
}

func (t *target) Drain(ctx context.Context) error {
	resp, err := t.exchange(ctx, http.MethodPost, "_drain", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("Worker Run drain HTTP status %d: %w", resp.StatusCode, agentrun.ErrUnavailable)
	}
	return nil
}
