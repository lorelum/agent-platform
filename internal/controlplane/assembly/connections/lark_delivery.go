package connections

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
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

type LarkProjection struct {
	Revision         string
	RefreshForbidden bool
}

const larkRecheckBudget = 2 * time.Second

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
	projection, err := s.secrets.ProjectLark(ctx, worker, selected)
	return projection.Revision, err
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
	budget := larkRecheckBudget
	return s.deliver(ctx, worker, selected, &budget), nil
}

func (s *LarkService) redeliver(ctx context.Context, worker, configID string, budget *time.Duration) LarkDelivery {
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
	return s.deliver(ctx, worker, selected, budget)
}

func (s *LarkService) deliver(ctx context.Context, worker string, selected LarkConfig, budget *time.Duration) LarkDelivery {
	result := LarkDelivery{WorkerID: worker, ConfigID: selected.ID, Delivery: "unknown", Adoption: "unknown"}
	projection, err := s.secrets.ProjectLark(ctx, worker, selected)
	if err != nil {
		result.Delivery = "failed"
		result.Reason = "delivery-write-unconfirmed"
		return result
	}
	revision := projection.Revision
	result.Revision = revision
	result.Reason = "projection-unconfirmed"
	if s.runtime == nil {
		return result
	}
	params := map[string]any{"configId": selected.ID, "appId": selected.AppID, "revision": revision}
	type statusReply struct {
		Revision string `json:"revision"`
		Delivery string `json:"delivery"`
		Adoption string `json:"adoption"`
	}
	// A revision match starts native auth. The polling window limits dispatch,
	// not the lifetime of an already dispatched status call.
	check := func() (statusReply, bool) {
		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		var reply statusReply
		raw, err := s.runtime.Call(callCtx, worker, "lark/status", params)
		ok := err == nil && json.Unmarshal(raw, &reply) == nil
		return reply, ok
	}
	status, ok := check()
	// Charge only extra waits and calls to the serial fanout. Every worker
	// retains its initial status call even if an earlier projection was slow.
	if ok && status.Revision != revision && !projection.RefreshForbidden && *budget > 0 {
		start := time.Now()
		deadline := start.Add(*budget)
		defer func() { *budget -= time.Since(start) }()
		for ok && status.Revision != revision {
			select {
			case <-ctx.Done():
				return result
			case <-time.After(min(200*time.Millisecond, time.Until(deadline))):
				if ctx.Err() != nil || !time.Now().Before(deadline) {
					return result
				}
				status, ok = check()
			}
		}
	}
	if !ok || status.Revision != revision || status.Delivery != "succeeded" {
		return result
	}
	result.Reason = ""
	result.Delivery = "succeeded"
	if status.Adoption == "succeeded" || status.Adoption == "failed" {
		result.Adoption = status.Adoption
	}
	return result
}
