package usecase

import (
	"context"
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

type WorkerAccountEffect struct {
	ID             string `json:"id"`
	Accepted       bool   `json:"accepted"`
	Outcome        string `json:"outcome"`
	Status         string `json:"status,omitempty"`
	Scale          string `json:"scale,omitempty"`
	RestorePending bool   `json:"restorePending"`
	Error          string `json:"error,omitempty"`
}
type UserEnabledResult struct {
	User    accounts.User         `json:"user"`
	Workers []WorkerAccountEffect `json:"workers"`
	Error   string                `json:"error,omitempty"`
}

func (c *Creator) SetUserEnabled(ctx context.Context, service *accounts.Service, actor, id string, enabled bool) (UserEnabledResult, error) {
	result := UserEnabledResult{Workers: []WorkerAccountEffect{}}
	users, err := service.List(ctx, actor)
	if err != nil {
		return result, err
	}
	if id == actor {
		return result, accounts.ErrForbidden
	}
	wasEnabled := false
	found := false
	for _, user := range users {
		if user.ID == id {
			wasEnabled = user.Enabled
			found = true
			break
		}
	}
	if !found {
		return result, apperr.ErrNotFound
	}
	user, err := service.SetEnabled(ctx, actor, id, enabled)
	if user.ID == "" {
		return result, err
	}
	result.User = user
	if err != nil {
		result.Error = err.Error()
	}
	// Revocation is committed before any potentially slow resource operation.
	ctx = accounts.WithAccess(context.WithoutCancel(ctx), accounts.Access{ActorID: actor, OwnerID: id})
	workers, err := c.store.ListContainers(ctx)
	if err != nil {
		result.Error = "account changed; worker enumeration failed"
		return result, nil
	}
	for _, worker := range workers {
		item := WorkerAccountEffect{ID: worker.ID, Status: worker.Status, RestorePending: worker.DisabledRelease, Outcome: "unchanged"}
		if !enabled {
			release, releaseErr := c.environment.ReleaseForDisable(ctx, worker.ID)
			item.Scale = release.Scale
			item.Accepted = release.Accepted
			if release.Accepted {
				item.Outcome = "accepted"
				item.Status = "released"
				item.RestorePending = worker.Status == "running" || worker.DisabledRelease
			}
			if releaseErr != nil {
				item.Error = releaseErr.Error()
				if errors.Is(releaseErr, apperr.ErrOperationBusy) {
					item.Outcome = "busy"
				} else {
					item.Outcome = "failed"
				}
			}
		} else if worker.DisabledRelease && wasEnabled {
			item.Outcome = "manual"
		} else if worker.DisabledRelease && worker.Status == "released" {
			accepted, wakeErr := c.environment.RequestWake(ctx, worker.ID)
			if wakeErr == nil {
				item.Outcome = "accepted"
				item.Accepted = true
				item.Status = accepted.Status
			} else {
				item.Outcome = "failed"
				item.Error = wakeErr.Error()
				if errors.Is(wakeErr, apperr.ErrConflict) && !errors.Is(wakeErr, environment.ErrInvalidState) {
					item.Outcome = "busy"
				}
			}
		} else if worker.DisabledRelease {
			item.Outcome = "manual"
		}
		c.environment.AuditFor(ctx, "container.account-state", "container:"+worker.ID, map[string]any{"enabled": enabled, "outcome": item.Outcome, "status": item.Status, "scale": item.Scale, "restorePending": item.RestorePending})
		result.Workers = append(result.Workers, item)
	}
	return result, nil
}
