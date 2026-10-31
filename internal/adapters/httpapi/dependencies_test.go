package httpapi

import (
	"github.com/lorelum/agent-platform/internal/adapters/gatewayclient"
	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	config "github.com/lorelum/agent-platform/internal/settings"
	"log/slog"
)

type httpTestCreator struct {
	*controlplane.Creator
	lifecycle *environment.Service
	configApp *agentconfig.Application
}

func newHTTPTestCreator(store *sqlite.Store, operator environment.WorkerOperator, waiter environment.ReadyWaiter, registrar environment.RuntimeRegistrar, cfg *config.Config, logger *slog.Logger) *httpTestCreator {
	lifecycle := environment.NewService(store, operator, waiter, registrar, cfg, logger)
	max := 10
	if cfg != nil && cfg.MaxContainers > 0 {
		max = cfg.MaxContainers
	}
	app := agentconfig.NewApplication(store, nil, lifecycle, nil, nil)
	return &httpTestCreator{Creator: controlplane.NewCreator(store, lifecycle, app, agentconfig.NewCodexService(store), max), lifecycle: lifecycle, configApp: app}
}
func fixtureStore(server *Server) *sqlite.Store { return server.containers.(*sqlite.Store) }
func setHTTPTestCreator(server *Server, creator *httpTestCreator) {
	server.creator = creator.Creator
	server.lifecycle = creator.lifecycle
	server.agentconfig = creator.configApp
	setHTTPRuntime(server, nil)
}
func setHTTPRuntime(server *Server, runtime skills.SkillsRuntime) {
	store := fixtureStore(server)
	facts := controlplane.ContentFacts{Environment: server.lifecycle}
	server.skillsApp = skills.NewApplication(store, runtime, facts, server.lifecycle, server.logger)
	server.instructionsApp = instructions.NewApplication(store, runtime, facts, server.lifecycle, server.logger)
	server.creator.SetSkillsApplication(server.skillsApp)
	server.creator.SetInstructionsApplication(server.instructionsApp)
}
func newServer(cfg *config.Config, store *sqlite.Store, logger *slog.Logger, gateway gatewayclient.Client, creator *httpTestCreator) *Server {
	repositories := Repositories{Containers: store, Combinations: store, Catalog: store, TaskAssets: store, Skills: store, Instructions: store, Connections: store, Audit: store, Health: store}
	server := NewServerWithCreator(cfg, repositories, logger, gateway, nil, nil, nil, skills.New(store), nil, agentconfig.NewCodexService(store), nil)
	server.lifecycle = environment.NewService(store, nil, nil, nil, cfg, logger)
	if creator != nil {
		setHTTPTestCreator(server, creator)
	}
	return server
}
