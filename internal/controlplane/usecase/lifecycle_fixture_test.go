package usecase_test

import (
	"context"
	"log/slog"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes/k8stest"
	storage "github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane/config"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
)

const fixtureGitHubConfigID = "github-000000000001"
const fixtureLarkConfigID = "lark-000000000001"
const fixtureCatalogProfileID = "prof-creation"

func seedCreationFixtures(t *testing.T, store *storage.Store) {
	t.Helper()
	ctx := context.Background()
	if err := store.CreateGitHubConfig(ctx, connections.GitHubConfig{ID: fixtureGitHubConfigID, Name: "creation", AccountID: 123, Login: "fixture", SecretName: fixtureGitHubConfigID + "-oauth"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveLarkConfig(ctx, connections.LarkConfig{ID: fixtureLarkConfigID, Name: "creation", AppID: "cli_fixture", Brand: "feishu"}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: fixtureCatalogProfileID, Framework: "codex", Name: "creation", UpstreamAlias: "fixture-responses", DataJSON: `{"entries":[{"displayName":"Fixture","model":"fixture","contextWindow":400000,"reasoningLevels":["low"]}]}`}); err != nil {
		t.Fatal(err)
	}
}

// newLifecycleServices wires real owners against the isolated SQL and runtime fixtures.
func newLifecycleServices(store *storage.Store, operator environment.WorkerOperator, waiter environment.ReadyWaiter, registrar environment.RuntimeRegistrar, cfg *config.Config, logger *slog.Logger, opts ...func(*usecase.CreatorDeps)) (*usecase.Creator, *environment.Service) {
	coordinator, lifecycle, _ := newLifecycleServicesWithConfig(store, operator, waiter, registrar, cfg, logger, nil, nil, nil, opts...)
	return coordinator, lifecycle
}

func newLifecycleServicesWithConfig(store *storage.Store, operator environment.WorkerOperator, waiter environment.ReadyWaiter, registrar environment.RuntimeRegistrar, cfg *config.Config, logger *slog.Logger, profiles *agentconfig.Service, catalog agentconfig.CatalogReloader, omp agentconfig.OMPConfigReloader, opts ...func(*usecase.CreatorDeps)) (*usecase.Creator, *environment.Service, *agentconfig.Application) {
	namespace := ""
	maxContainers := 0
	if cfg != nil {
		namespace = cfg.K8sNamespace
		maxContainers = cfg.MaxContainers
	}
	lifecycle := environment.NewService(store, operator, waiter, registrar, namespace, logger)
	app := agentconfig.NewApplication(store, profiles, lifecycle, catalog, omp)
	fixture, err := k8stest.OpenGitHubFixture()
	if err != nil {
		panic(err)
	}
	secrets := fixture.Secrets
	if err := secrets.WriteGitHubToken(context.Background(), fixtureGitHubConfigID, []byte("synthetic-creation-credential")); err != nil {
		panic(err)
	}
	if err := fixture.LarkSecrets.WriteLarkSecret(context.Background(), fixtureLarkConfigID, []byte("synthetic-lark-credential")); err != nil {
		panic(err)
	}
	deps := usecase.CreatorDeps{
		Store:             store,
		Environment:       lifecycle,
		AgentConfig:       app,
		OMPConfig:         profiles,
		GitHub:            connections.New(store, secrets, nil),
		Lark:              connections.NewLark(store, fixture.LarkSecrets, nil),
		ResponsesUpstream: func(context.Context) (string, error) { return "fixture-responses", nil },
		MaxContainers:     maxContainers,
	}
	for _, opt := range opts {
		opt(&deps)
	}
	coordinator := usecase.NewCreator(deps)
	return coordinator, lifecycle, app
}
