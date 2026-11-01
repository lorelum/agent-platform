package controlplane_test

import (
	"context"
	"log/slog"
	"testing"

	k8s "github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	storage "github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	config "github.com/lorelum/agent-platform/internal/settings"
	"k8s.io/client-go/kubernetes/fake"
)

const fixtureGitHubConfigID = "github-000000000001"
const fixtureCatalogProfileID = "prof-creation"

func seedCreationFixtures(t *testing.T, store *storage.Store) {
	t.Helper()
	ctx := context.Background()
	if err := store.CreateGitHubConfig(ctx, connections.GitHubConfig{ID: fixtureGitHubConfigID, Name: "creation", AccountID: 123, Login: "fixture", SecretName: fixtureGitHubConfigID + "-oauth"}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: fixtureCatalogProfileID, Framework: "codex", Name: "creation", UpstreamAlias: "fixture-responses", DataJSON: `{"entries":[{"displayName":"Fixture","model":"fixture","contextWindow":400000,"reasoningLevels":["low"]}]}`}); err != nil {
		t.Fatal(err)
	}
}

// newLifecycleServices wires real owners against the isolated SQL and runtime fixtures.
func newLifecycleServices(store *storage.Store, operator environment.WorkerOperator, waiter environment.ReadyWaiter, registrar environment.RuntimeRegistrar, cfg *config.Config, logger *slog.Logger) (*controlplane.Creator, *environment.Service) {
	coordinator, lifecycle, _ := newLifecycleServicesWithConfig(store, operator, waiter, registrar, cfg, logger, nil, nil, nil)
	return coordinator, lifecycle
}

func newLifecycleServicesWithConfig(store *storage.Store, operator environment.WorkerOperator, waiter environment.ReadyWaiter, registrar environment.RuntimeRegistrar, cfg *config.Config, logger *slog.Logger, profiles *agentconfig.Service, catalog agentconfig.CatalogReloader, omp agentconfig.OMPConfigReloader) (*controlplane.Creator, *environment.Service, *agentconfig.Application) {
	lifecycle := environment.NewService(store, operator, waiter, registrar, cfg, logger)
	app := agentconfig.NewApplication(store, profiles, lifecycle, catalog, omp)
	coordinator := controlplane.NewCreator(store, lifecycle, app, agentconfig.NewCodexService(store), cfg.MaxContainers)
	client, err := k8s.NewClientWithClientset(fake.NewClientset(), "agents")
	if err != nil {
		panic(err)
	}
	secrets := k8s.NewGitHubSecrets(client)
	if err := secrets.WriteGitHubToken(context.Background(), fixtureGitHubConfigID, []byte("synthetic-creation-credential")); err != nil {
		panic(err)
	}
	coordinator.SetGitHubConfigService(connections.New(store, secrets, nil))
	coordinator.SetResponsesUpstream(func(context.Context) (string, error) { return "fixture-responses", nil })
	return coordinator, lifecycle, app
}
