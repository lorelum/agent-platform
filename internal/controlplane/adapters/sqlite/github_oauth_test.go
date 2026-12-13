package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/pressly/goose/v3"
)

func TestOAuthMigrationPreservesAccountAndSharedWorkerSelections(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	goose.SetBaseFS(migrationsFS)
	if err := goose.SetDialect("sqlite"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, "migrations", 21); err != nil {
		t.Fatal(err)
	}
	c := connections.GitHubConfig{ID: "github-000000000001", Name: "shared", AccountID: 123, Login: "same-account", SecretName: "github-000000000001-pat"}
	if _, err := db.Exec(`INSERT INTO github_configs(id,name,account_id,login,secret_name) VALUES(?,?,?,?,?)`, c.ID, c.Name, c.AccountID, c.Login, c.SecretName); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"first", "second"} {
		if _, err := db.Exec(`INSERT INTO containers(id,name,framework,status,config_json) VALUES(?,?,'codex','released','{}')`, id, id); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO container_github_configs(container_id,config_id) VALUES(?,?)`, id, c.ID); err != nil {
			t.Fatal(err)
		}
	}
	before, err := legacyContainers(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	after, err := upgraded.ListContainers(ctx)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("migration changed workers/data references", err)
	}
	migrated, err := upgraded.GetGitHubConfig(ctx, c.ID)
	if err != nil || migrated.AccountID != c.AccountID || migrated.Login != c.Login || migrated.SecretName != c.ID+"-oauth" {
		t.Fatal("account identity lost or legacy supply retained", migrated, err)
	}
	for _, id := range []string{"first", "second"} {
		selected, err := upgraded.ContainerGitHubConfig(ctx, id)
		if err != nil || selected != c.ID {
			t.Fatal("worker selection lost", err)
		}
		secret, err := connections.SelectedSecret(ctx, upgraded, id)
		if err != nil || secret != c.ID+"-oauth" {
			t.Fatal("recovery can still supply PAT", secret, err)
		}
	}
	if err := upgraded.DeleteGitHubConfig(ctx, c.ID); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("shared deletion guard lost", err)
	}
	if err := upgraded.DeleteContainer(ctx, "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := upgraded.GetGitHubConfig(ctx, c.ID); err != nil {
		t.Fatal("purge removed shared config", err)
	}
	if selected, err := upgraded.ContainerGitHubConfig(ctx, "second"); err != nil || selected != c.ID {
		t.Fatal("purge changed another worker", err)
	}
}
