package omp

import (
	"context"
	"encoding/json"
	"fmt"
)

// refreshMethod is the worker ops IPC method for file delivery confirmation,
// provider-directory refresh and per-session native reload (ADR 0030 shape).
const refreshMethod = "agent/refresh-omp-config"

// Caller issues one IPC call to a registered worker (satisfied by *workerops.Manager).
type Caller interface {
	Call(ctx context.Context, containerID, method string, params any) (json.RawMessage, error)
}

// ConfigReloader applies the already-projected OMP files inside the existing Pod.
type ConfigReloader struct{ caller Caller }

func NewConfigReloader(caller Caller) *ConfigReloader { return &ConfigReloader{caller: caller} }

// ReloadConfig requires both exact file hashes; old/incompatible workers fail closed.
func (r *ConfigReloader) ReloadConfig(ctx context.Context, containerID, configSHA256, modelsSHA256 string) (*Activation, error) {
	raw, err := r.caller.Call(ctx, containerID, refreshMethod, map[string]any{
		"configSHA256": configSHA256,
		"modelsSHA256": modelsSHA256,
	})
	if err != nil {
		return nil, fmt.Errorf("ipc omp activation unconfirmed: %w", err)
	}
	return decodeActivation(raw, configSHA256, modelsSHA256)
}
