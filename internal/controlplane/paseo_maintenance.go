package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/paseo"
)

type paseoMaintenanceIPC interface {
	Call(ctx context.Context, id, method string, params any) (json.RawMessage, error)
	CallForPod(ctx context.Context, id, podUID, method string, params any) (json.RawMessage, error)
}

// PaseoMaintenanceRuntime is used only by accepted assembly operations that
// already hold the worker lock. Neither signing nor dispatch calls Central.
type PaseoMaintenanceRuntime struct {
	link *PaseoLink
	ipc  paseoMaintenanceIPC
}

func NewPaseoMaintenanceRuntime(link *PaseoLink, ipc paseoMaintenanceIPC) *PaseoMaintenanceRuntime {
	return &PaseoMaintenanceRuntime{link: link, ipc: ipc}
}

func (r *PaseoMaintenanceRuntime) Call(ctx context.Context, id, method string, params any) (json.RawMessage, error) {
	switch method {
	case "skills/apply", "instructions/apply", "mcp/apply", "agent/refresh-codex-catalog", "agent/refresh-omp-config":
	default:
		return r.ipc.Call(ctx, id, method, params)
	}
	container, err := r.link.env.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	var refs environment.K8sRefs
	if err := json.Unmarshal([]byte(container.K8sRefsJSON), &refs); err != nil || refs.UnsupportedPaseoMode() {
		return nil, fmt.Errorf("Paseo maintenance mode unavailable: %w", apperr.ErrConflict)
	}
	if refs.Combination == nil || refs.Combination.PaseoLinkVersion != paseo.RemoteLinkVersion {
		return r.ipc.Call(ctx, id, method, params)
	}
	var payload map[string]json.RawMessage
	encoded, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("encode worker reload parameters: %w", err)
	}
	if err := json.Unmarshal(encoded, &payload); err != nil || payload == nil {
		return nil, fmt.Errorf("worker reload requires object parameters: %w", apperr.ErrInvalid)
	}
	switch method {
	case "skills/apply", "instructions/apply", "mcp/apply":
		if string(payload["reload"]) != "true" {
			return r.ipc.Call(ctx, id, method, params)
		}
	}
	podUID, token, err := r.link.signMaintenanceLocked(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("authorize Paseo maintenance: %w", err)
	}
	wireToken, err := json.Marshal(token)
	if err != nil {
		return nil, fmt.Errorf("encode Paseo maintenance authorization: %w", err)
	}
	payload["paseoMaintenanceGrant"] = wireToken
	return r.ipc.CallForPod(ctx, id, podUID, method, payload)
}

func (s *PaseoLink) signMaintenanceLocked(ctx context.Context, id string) (string, string, error) {
	// MCP can wait for projection and reload both providers within its 400s operation.
	deadline := time.Now().Add(paseo.MaintenanceTTL - time.Second)
	if operationDeadline, ok := ctx.Deadline(); ok && operationDeadline.Before(deadline) {
		deadline = operationDeadline
	}
	observe, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	target, err := s.observeTarget(observe, id)
	if err != nil {
		return "", "", err
	}
	owner, err := s.accounts.ResourceOwner(observe, "containers", id)
	if err != nil {
		return "", "", err
	}
	if owner == "" || !time.Now().Before(deadline) {
		return "", "", paseoError(PaseoRevoked, nil)
	}
	grant := paseo.MaintenanceGrant{
		Version: 1, Purpose: "maintenance", Hostname: id + "." + s.suffix,
		WorkerID: id, PodUID: target.pod.UID, ServerID: target.serverID, Endpoint: target.endpoint, RemoteTarget: *target.remote,
		LeaseID: paseo.NewLeaseID(), PrincipalID: owner, ExpiresAt: deadline.UnixMilli(),
		Permissions: []string{"daemon.read", "workspace.read", "workspace.write"},
	}
	token, err := paseo.SignMaintenanceGrant(s.private, grant)
	return target.pod.UID, token, err
}
