package controlplane_test

import (
	storage "github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	config "github.com/lorelum/agent-platform/internal/settings"
	"log/slog"
)

// newLifecycleServices wires real owners against the isolated SQL and runtime fixtures.
func newLifecycleServices(store *storage.Store, operator environment.WorkerOperator, waiter environment.ReadyWaiter, registrar environment.RuntimeRegistrar, cfg *config.Config, logger *slog.Logger) (*controlplane.Creator, *environment.Service) {
	coordinator, lifecycle, _ := newLifecycleServicesWithConfig(store, operator, waiter, registrar, cfg, logger, nil, nil, nil)
	return coordinator, lifecycle
}

func newLifecycleServicesWithConfig(store *storage.Store, operator environment.WorkerOperator, waiter environment.ReadyWaiter, registrar environment.RuntimeRegistrar, cfg *config.Config, logger *slog.Logger, profiles *agentconfig.Service, catalog agentconfig.CatalogReloader, omp agentconfig.OMPConfigReloader) (*controlplane.Creator, *environment.Service, *agentconfig.Application) {
	lifecycle := environment.NewService(store, operator, waiter, registrar, cfg, logger)
	app := agentconfig.NewApplication(store, profiles, lifecycle, catalog, omp)
	coordinator := controlplane.NewCreator(store, lifecycle, app, agentconfig.NewCodexService(store), cfg.MaxContainers)
	return coordinator, lifecycle, app
}
