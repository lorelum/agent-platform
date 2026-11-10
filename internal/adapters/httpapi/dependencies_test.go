package httpapi

import (
	"context"
	"log/slog"
	"testing"

	"github.com/lorelum/agent-platform/internal/adapters/gatewayclient"
	"github.com/lorelum/agent-platform/internal/adapters/kubernetes/k8stest"
	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"github.com/lorelum/agent-platform/internal/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	config "github.com/lorelum/agent-platform/internal/settings"
)

type httpTestCreator struct {
	*controlplane.Creator
	lifecycle *environment.Service
	configApp *agentconfig.Application
}

func seedHTTPAdmission(t *testing.T, server *Server) k8stest.GitHubFixture {
	t.Helper()
	ctx := context.Background()
	store := fixtureStore(server)
	id := "github-000000000001"
	if err := store.CreateGitHubConfig(ctx, connections.GitHubConfig{ID: id, Name: "creation", AccountID: 123, Login: "fixture", SecretName: id + "-oauth"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveLarkConfig(ctx, connections.LarkConfig{ID: "lark-000000000001", Name: "creation", AppID: "cli_fixture", Brand: "feishu"}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: "prof-creation", Framework: "codex", Name: "creation", UpstreamAlias: "fixture-responses", DataJSON: `{"entries":[{"displayName":"Fixture","model":"fixture","contextWindow":400000,"reasoningLevels":["low"]}]}`}); err != nil {
		t.Fatal(err)
	}
	fixture := k8stest.NewGitHubFixture(t)
	if err := fixture.Secrets.WriteGitHubToken(ctx, id, []byte("synthetic-creation-credential")); err != nil {
		t.Fatal(err)
	}
	service := connections.New(store, fixture.Secrets, nil)
	server.SetGitHubConfigService(service)
	server.creator.SetGitHubConfigService(service)
	if err := fixture.LarkSecrets.WriteLarkSecret(ctx, "lark-000000000001", []byte("synthetic-lark-credential")); err != nil {
		t.Fatal(err)
	}
	lark := connections.NewLark(store, fixture.LarkSecrets, nil)
	server.SetLarkService(lark)
	server.creator.SetLarkService(lark)
	server.creator.SetResponsesUpstream(func(context.Context) (string, error) { return "fixture-responses", nil })
	return fixture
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
