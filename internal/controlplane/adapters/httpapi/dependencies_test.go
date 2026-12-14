package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/gatewayclient"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes/k8stest"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane/config"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
)

type httpTestCreator struct {
	*usecase.Creator
	lifecycle *environment.Service
	configApp *agentconfig.Application
}

func seedHTTPAdmission(t *testing.T, server *Server) k8stest.GitHubFixture {
	t.Helper()
	ctx := context.Background()
	admin, err := server.accounts.Administrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ctx = accounts.WithAccess(ctx, accounts.Access{ActorID: admin.ID, OwnerID: admin.ID})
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
	server.github = service
	if err := fixture.LarkSecrets.WriteLarkSecret(ctx, "lark-000000000001", []byte("synthetic-lark-credential")); err != nil {
		t.Fatal(err)
	}
	lark := connections.NewLark(store, fixture.LarkSecrets, nil)
	server.lark = lark
	rebuildHTTPTestCreator(server, func(context.Context) (string, error) { return "fixture-responses", nil })
	return fixture
}

func newHTTPTestCreator(store *sqlite.Store, operator environment.WorkerOperator, waiter environment.ReadyWaiter, registrar environment.RuntimeRegistrar, cfg *config.Config, logger *slog.Logger) *httpTestCreator {
	namespace := ""
	max := 10
	if cfg != nil {
		namespace = cfg.K8sNamespace
		if cfg.MaxContainers > 0 {
			max = cfg.MaxContainers
		}
	}
	lifecycle := environment.NewService(store, operator, waiter, registrar, namespace, logger)
	app := agentconfig.NewApplication(store, nil, lifecycle, nil, nil)
	return &httpTestCreator{
		Creator: usecase.NewCreator(usecase.CreatorDeps{
			Store:         store,
			Environment:   lifecycle,
			AgentConfig:   app,
			MaxContainers: max,
		}),
		lifecycle: lifecycle,
		configApp: app,
	}
}
func fixtureStore(server *Server) *sqlite.Store { return server.containers.(*sqlite.Store) }
func rebuildHTTPTestCreator(server *Server, responsesUpstream func(context.Context) (string, error)) {
	max := 10
	if server.cfg != nil && server.cfg.MaxContainers > 0 {
		max = server.cfg.MaxContainers
	}
	server.creator = usecase.NewCreator(usecase.CreatorDeps{
		Store:             fixtureStore(server),
		Environment:       server.lifecycle,
		AgentConfig:       server.agentconfig,
		OMPConfig:         server.omp,
		GitHub:            server.github,
		Lark:              server.lark,
		Skills:            server.skillsApp,
		Instructions:      server.instructionsApp,
		MCP:               server.mcp,
		ResponsesUpstream: responsesUpstream,
		MaxContainers:     max,
	})
}
func setHTTPTestCreator(server *Server, creator *httpTestCreator) {
	server.creator = creator.Creator
	server.lifecycle = creator.lifecycle
	server.agentconfig = creator.configApp
	setHTTPRuntime(server, nil)
}
func setHTTPRuntime(server *Server, runtime skills.SkillsRuntime) {
	store := fixtureStore(server)
	facts := usecase.ContentFacts{Environment: server.lifecycle}
	server.skillsApp = skills.NewApplication(store, runtime, facts, server.lifecycle, server.logger)
	server.instructionsApp = instructions.NewApplication(store, runtime, facts, server.lifecycle, server.logger)
	rebuildHTTPTestCreator(server, nil)
}

var fixturePassword = func() string {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}()

func newServer(cfg *config.Config, store *sqlite.Store, logger *slog.Logger, gateway gatewayclient.Client, creator *httpTestCreator) *Server {
	accountService, err := accounts.NewWithMinCostForTest(store)
	if err != nil {
		panic(err)
	}
	if _, err = store.Administrator(context.Background()); errors.Is(err, apperr.ErrNotFound) {
		if _, err = accountService.Initialize(context.Background(), "operator", fixturePassword); err != nil {
			panic(err)
		}
	} else if err != nil {
		panic(err)
	}
	if creator == nil {
		creator = newHTTPTestCreator(store, nil, nil, nil, cfg, logger)
	}
	repositories := Repositories{Containers: store, Combinations: store, Catalog: store, TaskAssets: store, Skills: store, Instructions: store, Connections: store, Audit: store, Health: store}
	server := NewServer(ServerDeps{
		Config:       cfg,
		Repositories: repositories,
		Logger:       logger,
		Gateway:      gateway,
		Accounts:     accountService,
		SkillContent: skills.New(store),
		CodexConfig:  agentconfig.NewCodexService(store),
	})
	setHTTPTestCreator(server, creator)
	return server
}
