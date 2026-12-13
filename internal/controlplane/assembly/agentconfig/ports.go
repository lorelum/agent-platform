package agentconfig

import (
	"context"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/native/codex"
	"github.com/lorelum/agent-platform/internal/controlplane/native/omp"
)

type RuntimeStore interface {
	GetContainer(context.Context, string) (environment.Container, error)
	GetAppliedOMPConfig(context.Context, string) (AppliedOMPConfig, bool, error)
	SetAppliedOMPConfig(context.Context, string, *AppliedOMPInput) error
	GetCatalogProfile(context.Context, string) (CatalogProfile, error)
	SetContainerCatalogProfile(context.Context, string, string, string) error
}
type Environment interface {
	Lock(string) func()
	ReconcileConfig(ctx context.Context, container environment.Container, modelsChanged bool) (environment.ConfigProjection, error)
	AuditFor(context.Context, string, string, any)
	OperatorAvailable() bool
}
type CatalogReloader interface {
	ReloadCatalog(context.Context, string, string) (*codex.CatalogActivation, error)
}
type OMPConfigReloader interface {
	ReloadConfig(context.Context, string, string, string) (*omp.Activation, error)
}
