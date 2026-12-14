package sqlite

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/native/codex"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"github.com/lorelum/agent-platform/internal/workercontract/mcpprojection"
	"strings"
	"testing"
)

func TestPrivateOwnershipScopesAcceptanceAndMigration(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	service, err := accounts.NewWithMinCostForTest(s)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := service.Initialize(ctx, "admin", rand.Text())
	if err != nil {
		t.Fatal(err)
	}
	issued, err := service.Create(ctx, admin.ID, "member")
	if err != nil {
		t.Fatal(err)
	}
	// Rebuilding private-source tables must retain Lark's immutable identity.
	if _, err := s.db.Exec(`INSERT INTO lark_configs(id,name,app_id,brand,owner_user_id) VALUES('lark-identity','Lark','original-app','feishu',?)`, admin.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE lark_configs SET app_id='another-app' WHERE id='lark-identity'`); err == nil {
		t.Fatal("ownership migration removed Lark identity immutability")
	}
	var appID string
	if err := s.db.QueryRow(`SELECT app_id FROM lark_configs WHERE id='lark-identity'`).Scan(&appID); err != nil || appID != "original-app" {
		t.Fatalf("immutable identity changed: %q %v", appID, err)
	}
	a := accounts.WithAccess(ctx, accounts.Access{ActorID: admin.ID, OwnerID: admin.ID})
	b := accounts.WithAccess(ctx, accounts.Access{ActorID: issued.User.ID, OwnerID: issued.User.ID})
	for i, owner := range []context.Context{a, b} {
		id := []string{"a", "b"}[i]
		if err := s.CreateCatalogProfile(owner, &agentconfig.CatalogProfile{ID: id, Name: "same", Framework: "codex", DataJSON: `{"entries":[{"displayName":"Model","model":"model","contextWindow":123,"reasoningLevels":["low"]}]}`, UpstreamAlias: "provided"}); err != nil {
			t.Fatal(err)
		}
		input := &usecase.CreateEnvironmentInput{Container: environment.Container{ID: id, Name: "same", Framework: "codex", CatalogProfileID: id}, ResidentAgents: []string{"codex"}, CatalogUpstreamAlias: "provided"}
		got, replay, err := s.CreateContainerIdempotent(owner, input, "same-key", "same-hash", 10)
		if err != nil || replay || got.ID != id {
			t.Fatalf("private acceptance failed: %v", err)
		}
	}
	if _, err := s.GetCatalogProfile(a, "b"); !errors.Is(err, accounts.ErrForbidden) {
		t.Fatal("foreign source visible")
	}
	page, err := s.ListContainersPageFiltered(a, environment.ContainerListFilter{}, "", 1)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != "a" || page.NextPageToken != "" {
		t.Fatal("ownership was not applied before pagination")
	}
	if err := s.SetContainerCatalogProfile(a, "a", "b", "{}"); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("cross-owner binding accepted")
	}
	if _, err := s.db.Exec(`UPDATE containers SET owner_user_id=NULL,catalog_snapshot_json=NULL WHERE id='a'`); err != nil {
		t.Fatal(err)
	}
	if err := s.MigrateOwnership(ctx, OwnershipMapping{Owners: map[string]map[string]string{"containers": {"a": admin.ID}}}); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("missing original catalog silently backfilled")
	}
	catalogData := `{"entries":[{"displayName":"one","model":"one","contextWindow":128000,"reasoningLevels":["low"]},{"displayName":"two","model":"two","contextWindow":128000,"reasoningLevels":["low"]},{"displayName":"three","model":"three","contextWindow":128000,"reasoningLevels":["low"]}]}`
	original, err := codex.PrepareConfig(&catalogData)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{"owners": map[string]map[string]string{"containers": {"a": admin.ID}}, "catalogs": map[string]any{"a": map[string]string{"profileId": "a", "configTOML": original.ConfigTOML, "modelCatalogJSON": original.ModelCatalogJSON}}})
	if err != nil {
		t.Fatal(err)
	}
	var mapping OwnershipMapping
	if err := json.Unmarshal(data, &mapping); err != nil {
		t.Fatal(err)
	}
	var owner any
	if err := s.db.QueryRow(`SELECT owner_user_id FROM containers WHERE id='a'`).Scan(&owner); err != nil || owner != nil {
		t.Fatal("failed mapping was not atomic")
	}
	validCatalog := mapping.Catalogs["a"]
	for name, raw := range map[string]string{
		"credential after large catalog": strings.TrimSuffix(original.ModelCatalogJSON, "}") + `,"token":"forbidden"}`,
		"exceeds ConfigMap capacity":     `{"description":"` + strings.Repeat("x", 1<<20) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			rejected := validCatalog
			rejected.ModelCatalogJSON = raw
			mapping.Catalogs["a"] = rejected
			if err := s.MigrateOwnership(ctx, mapping); err == nil {
				t.Fatal("unsafe original catalog accepted")
			}
			if err := s.db.QueryRow(`SELECT owner_user_id FROM containers WHERE id='a'`).Scan(&owner); err != nil || owner != nil {
				t.Fatal("rejected original catalog changed ownership")
			}
		})
	}
	mapping.Catalogs["a"] = validCatalog
	if err := s.MigrateOwnership(ctx, mapping); err != nil {
		t.Fatal(err)
	}
	migrated, err := s.GetContainer(a, "a")
	if err != nil {
		t.Fatal(err)
	}
	var accepted codex.Config
	if err := json.Unmarshal([]byte(migrated.CatalogSnapshotJSON), &accepted); err != nil {
		t.Fatal(err)
	}
	if migrated.OwnerUserID != admin.ID || accepted != original || migrated.CatalogProfileID != "a" {
		t.Fatal("migration changed stable ownership/binding or original accepted bytes")
	}
	if err := s.MigrateOwnership(ctx, mapping); err != nil {
		t.Fatal("identical migration is not repeatable")
	}

}

func TestMCPRetainedSnapshotSurvivesSourceDeletionWithoutAuthorizingNewContent(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if err := s.RegisterEnvironment(ctx, &environment.Container{ID: "retained", Name: "retained", Framework: "codex", Status: "running", K8sRefsJSON: `{"combination":{"mcpVersion":"1"}}`}); err != nil {
		t.Fatal(err)
	}
	worker, err := s.GetContainer(ctx, "retained")
	if err != nil {
		t.Fatal(err)
	}
	old, err := s.SaveMCPSource(ctx, mcpprojection.Source{ID: "old", Name: "old", Enabled: true, Transport: "stdio", Command: "old-tool"})
	if err != nil {
		t.Fatal(err)
	}
	state := mcp.State{Snapshot: mcpprojection.Snapshot{Agents: map[string][]mcpprojection.Source{"omp": {old}}}}
	if err := s.AcceptMCP(ctx, worker.ID, state, worker.DesiredRevision); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteMCPSource(ctx, old.ID, old.Revision); err != nil {
		t.Fatal(err)
	}
	state, err = s.GetMCPState(ctx, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	next, err := s.SaveMCPSource(ctx, mcpprojection.Source{ID: "next", Name: "next", Enabled: true, Transport: "stdio", Command: "next-tool"})
	if err != nil {
		t.Fatal(err)
	}
	state.Snapshot.Agents["codex"] = []mcpprojection.Source{next}
	if err := s.AcceptMCP(ctx, worker.ID, state, worker.DesiredRevision); err != nil {
		t.Fatal("unchanged accepted source was reread after deletion", err)
	}
	state, err = s.GetMCPState(ctx, worker.ID)
	if err != nil {
		t.Fatal(err)
	}
	if state.Snapshot.Agents["omp"][0].Command != old.Command || state.Snapshot.Agents["codex"][0].ID != next.ID {
		t.Fatal("acceptance changed another agent snapshot")
	}
	state.Snapshot.Agents["omp"][0].Command = "unaccepted-tool"
	if err := s.AcceptMCP(ctx, worker.ID, state, worker.DesiredRevision); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("deleted source authorized changed snapshot")
	}
}
