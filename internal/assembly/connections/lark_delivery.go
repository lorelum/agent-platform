package connections

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lorelum/agent-platform/internal/apperr"
)

type LarkWorkerFacts struct {
	Running   bool
	Supported bool
}

type LarkEnvironment interface {
	WaitLock(context.Context, string) (func(), error)
	LarkWorker(context.Context, string) (LarkWorkerFacts, error)
}

type LarkDelivery struct {
	WorkerID string `json:"workerId"`
	ConfigID string `json:"configId"`
	Revision string `json:"revision,omitempty"`
	Delivery string `json:"delivery"`
	Adoption string `json:"adoption"`
	Reason   string `json:"reason,omitempty"`
}

func (s *LarkService) SetEnvironment(environment LarkEnvironment) { s.environment = environment }

// Project reconstructs a derived delivery from the current accepted choice.
// Callers hold the environment operation lock, including ordinary recovery.
func (s *LarkService) Project(ctx context.Context, worker string) (string, error) {
	if s.secrets == nil {
		return "", ErrLarkUnavailable
	}
	selected, err := s.Selected(ctx, worker)
	if err != nil {
		return "", err
	}
	return s.secrets.ProjectLark(ctx, worker, selected)
}

func (s *LarkService) Inject(ctx context.Context, worker, configID string) (LarkDelivery, error) {
	result := LarkDelivery{WorkerID: worker, ConfigID: configID, Delivery: "unknown", Adoption: "unknown"}
	if s.environment == nil || s.runtime == nil || s.secrets == nil {
		return result, ErrLarkUnavailable
	}
	unlock, err := s.environment.WaitLock(ctx, worker)
	if err != nil {
		return result, err
	}
	defer unlock()
	facts, err := s.environment.LarkWorker(ctx, worker)
	if err != nil {
		return result, err
	}
	if !facts.Running || !facts.Supported {
		return result, fmt.Errorf("running worker with fixed Lark delivery required; explicit maintenance required for old workers: %w", apperr.ErrConflict)
	}
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	raw, err := s.runtime.Call(bounded, worker, "lark/status", map[string]any{})
	if err != nil {
		return result, err
	}
	var status struct {
		Supported bool `json:"supported"`
		Busy      bool `json:"busy"`
	}
	if err = json.Unmarshal(raw, &status); err != nil {
		return result, fmt.Errorf("decode Lark status: %w", err)
	}
	if status.Busy {
		return result, fmt.Errorf("%w: %w", ErrLarkLoginBusy, apperr.ErrConflict)
	}
	if !status.Supported {
		return result, fmt.Errorf("fixed Lark delivery required: %w", apperr.ErrConflict)
	}
	s.mu.Lock()
	var selected LarkConfig
	if configID != "" {
		selected, err = s.Resolve(ctx, configID)
	}
	if err == nil {
		err = s.store.SetContainerLarkConfig(ctx, worker, configID)
	}
	s.mu.Unlock()
	if err != nil {
		return result, err
	}
	return s.deliver(ctx, worker, selected), nil
}

func (s *LarkService) redeliver(ctx context.Context, worker, configID string) LarkDelivery {
	result := LarkDelivery{WorkerID: worker, ConfigID: configID, Delivery: "unknown", Adoption: "unknown"}
	if s.environment == nil {
		result.Reason = "runtime-unavailable"
		return result
	}
	unlock, err := s.environment.WaitLock(ctx, worker)
	if err != nil {
		result.Reason = "worker-busy"
		return result
	}
	defer unlock()
	// Re-read after acquiring the same lock as selection changes. A stale fanout
	// must never put A back into a worker that has already accepted B or removal.
	selected, err := s.Selected(ctx, worker)
	if err != nil {
		result.Reason = "selection-unconfirmed"
		return result
	}
	if selected.ID != configID {
		result.ConfigID = selected.ID
		result.Reason = "selection-changed"
		return result
	}
	facts, err := s.environment.LarkWorker(ctx, worker)
	if err != nil || !facts.Supported {
		result.Reason = "explicit-maintenance-required"
		return result
	}
	return s.deliver(ctx, worker, selected)
}

func (s *LarkService) deliver(ctx context.Context, worker string, selected LarkConfig) LarkDelivery {
	result := LarkDelivery{WorkerID: worker, ConfigID: selected.ID, Delivery: "unknown", Adoption: "unknown"}
	revision, err := s.secrets.ProjectLark(ctx, worker, selected)
	if err != nil {
		result.Delivery = "failed"
		result.Reason = "delivery-write-unconfirmed"
		return result
	}
	result.Revision = revision
	if s.runtime == nil {
		result.Reason = "projection-unconfirmed"
		return result
	}
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	raw, err := s.runtime.Call(bounded, worker, "lark/status", map[string]any{"configId": selected.ID, "appId": selected.AppID, "revision": revision})
	if err != nil {
		result.Reason = "projection-unconfirmed"
		return result
	}
	var status struct {
		Revision string `json:"revision"`
		Delivery string `json:"delivery"`
		Adoption string `json:"adoption"`
	}
	if json.Unmarshal(raw, &status) != nil || status.Revision != revision || status.Delivery != "succeeded" {
		result.Reason = "projection-unconfirmed"
		return result
	}
	result.Delivery = "succeeded"
	if status.Adoption == "succeeded" || status.Adoption == "failed" {
		result.Adoption = status.Adoption
	}
	return result
}
