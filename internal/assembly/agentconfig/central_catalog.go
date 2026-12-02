package agentconfig

import (
	"context"
	"time"

	"github.com/lorelum/agent-platform/internal/native/codex"
)

// CentralCatalogTarget identifies the bridge target and its matching healthy WorkerOps runtime.
type CentralCatalogTarget struct {
	ServerID          string
	PodUID            string
	Revision          int64
	RuntimeInstanceID string
}

// CentralCatalogResolver returns bound=false, nil only for standalone targets not selected
// for Central. A switching or unavailable selected target returns an error, not a fallback.
type CentralCatalogResolver func(context.Context, string) (target CentralCatalogTarget, bound bool, err error)

type CatalogProjectionVerifier interface {
	VerifyProjection(context.Context, string, string) (*codex.CatalogProjection, error)
}

type CentralCatalogActivator interface {
	ActivateCatalog(ctx context.Context, containerID, serverID string, modelIDs []string, current func(context.Context) bool, result *codex.CatalogActivation)
}

type centralCatalog struct {
	resolve CentralCatalogResolver
	verify  CatalogProjectionVerifier
	client  CentralCatalogActivator
}

// ConfigureCentralCatalog installs the shared trusted resolver and clients before serving requests.
func (c *Application) ConfigureCentralCatalog(resolve CentralCatalogResolver, verify CatalogProjectionVerifier, client CentralCatalogActivator) {
	c.central = &centralCatalog{resolve: resolve, verify: verify, client: client}
}

func (c *Application) activateCentralCatalog(ctx context.Context, containerID, serverID, sha string, current func(context.Context) bool) codex.CatalogActivation {
	result := codex.CatalogActivation{
		CatalogSHA256: sha,
		Discovery:     codex.ActivationOutcome{Status: "skipped", Reason: "projection-unconfirmed"},
		Directories:   []codex.DirectoryActivation{},
		Sessions:      []codex.SessionActivation{},
	}
	projectionCtx, cancel := context.WithTimeout(ctx, 125*time.Second)
	projection, err := c.central.verify.VerifyProjection(projectionCtx, containerID, sha)
	cancel()
	if !current(ctx) {
		result.File = codex.ActivationOutcome{Status: "unknown", Reason: "worker-generation-unconfirmed"}
		return result
	}
	if err != nil || projection == nil || projection.CatalogSHA256 != sha {
		result.File = codex.ActivationOutcome{Status: "unknown", Reason: "projection-unconfirmed"}
		return result
	}
	result.File = projection.File
	if result.File.Status == "succeeded" {
		c.central.client.ActivateCatalog(ctx, containerID, serverID, projection.ModelIDs, current, &result)
		// server_info does not carry Pod UID; an acknowledged RPC is not proof
		// that the same Worker generation remained current throughout the call.
		if !current(ctx) {
			result.Discovery = codex.ActivationOutcome{Status: "unknown", Reason: "worker-generation-unconfirmed"}
		}
	}
	return result
}
