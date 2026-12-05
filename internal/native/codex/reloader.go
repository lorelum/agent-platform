package codex

import (
	"context"
	"encoding/json"
	"fmt"
)

// Framework is the framework identifier of Codex resident workers.
const Framework = "codex"

// applyCatalogMethod is the Paseo-specific confirmation method of the worker ops runtime.
const applyCatalogMethod = "agent/refresh-codex-catalog"

// Caller issues one IPC call to a registered worker (satisfied by *workerops.Manager).
type Caller interface {
	Call(ctx context.Context, containerID, method string, params any) (json.RawMessage, error)
}

// CatalogReloader activates a delivered catalog through the target worker.
type CatalogReloader struct{ caller Caller }

func NewCatalogReloader(caller Caller) *CatalogReloader { return &CatalogReloader{caller: caller} }

// ReloadCatalog requires the Paseo-specific confirmation method. Old workers fail closed.
func (r *CatalogReloader) ReloadCatalog(ctx context.Context, containerID, catalogSHA256 string) (*CatalogActivation, error) {
	raw, err := r.caller.Call(ctx, containerID, applyCatalogMethod, map[string]any{"catalogSHA256": catalogSHA256})
	if err != nil {
		return nil, fmt.Errorf("ipc catalog activation unconfirmed: %w", err)
	}
	return decodeCatalogActivation(raw, catalogSHA256)
}
