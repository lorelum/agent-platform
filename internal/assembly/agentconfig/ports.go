package agentconfig

import (
	"context"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/codex"
	"github.com/lorelum/agent-platform/internal/native/omp"
)

type RuntimeStore interface {
	GetContainer(context.Context, string) (environment.Container, error)
	GetAppliedOMPConfig(context.Context, string) (AppliedOMPConfig, bool, error)
	SetAppliedOMPConfig(context.Context, string, *AppliedOMPInput) error
	GetCatalogProfile(context.Context, string) (CatalogProfile, error)
	SetContainerCatalogProfile(context.Context, string, string) error
}
type Environment interface {
	Lock(string) func()
	ReconcileConfig(context.Context, environment.Container) (environment.ConfigProjection, error)
	Audit(string, string, any)
	OperatorAvailable() bool
}
type CatalogReloader interface {
	ReloadCatalog(context.Context, string, string) (*codex.CatalogActivation, error)
}
type OMPConfigReloader interface {
	ReloadConfig(context.Context, string, string, string) (*omp.Activation, error)
}
type Application struct {
	store       RuntimeStore
	omp         *Service
	environment Environment
	reloader    CatalogReloader
	ompReloader OMPConfigReloader
}

func NewApplication(store RuntimeStore, profiles *Service, runtime Environment, catalog CatalogReloader, omp OMPConfigReloader) *Application {
	return &Application{store: store, omp: profiles, environment: runtime, reloader: catalog, ompReloader: omp}
}
func (c *Application) SetOMPConfigService(service *Service)            { c.omp = service }
func (c *Application) SetCatalogReloader(reloader CatalogReloader)     { c.reloader = reloader }
func (c *Application) SetOMPConfigReloader(reloader OMPConfigReloader) { c.ompReloader = reloader }
