package controlplane_test

import (
	storage "github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	config "github.com/lorelum/agent-platform/internal/settings"
	"log/slog"
)

// newLifecycleServices wires real owners against the isolated SQL and runtime fixtures.
func newLifecycleServices(store *storage.Store, operator environment.WorkerOperator, waiter environment.ReadyWaiter, registrar environment.RuntimeRegistrar, cfg *config.Config, logger *slog.Logger) (*controlplane.Creator, *environment.Service) {
	lifecycle := environment.NewService(store, operator, waiter, registrar, cfg, logger)
	coordinator := controlplane.NewCreator(store, lifecycle, cfg.MaxContainers)
	return coordinator, lifecycle
}
