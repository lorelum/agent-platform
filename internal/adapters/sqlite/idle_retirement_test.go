package sqlite

import (
	"context"
	"database/sql"
	agentconfig "github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	audit "github.com/lorelum/agent-platform/internal/audit"
	"github.com/pressly/goose/v3"
	"path/filepath"
	"reflect"
	"testing"
)

// The dropped policy must never survive as dormant release configuration.
func TestIdlePolicyColumnRetired(t *testing.T) {
	s := openTestStore(t)
	assertNoIdleColumn(t, s.db)
}

func assertNoIdleColumn(t *testing.T, db *sql.DB) {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('containers') WHERE name = 'idle_policy_json'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("idle policy column remains")
	}
}

func idleLegacyDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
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
	if err := goose.UpTo(db, "migrations", 8); err != nil {
		t.Fatal(err)
	}
	return path, db
}

func TestIdleRetirementUpgradeAndSchemaOnlyDown(t *testing.T) {
	ctx := context.Background()
	path, db := idleLegacyDB(t)
	legacy := &Store{db: db}
	for i, policy := range []any{nil, "", `{"exempt":false,"idleForMinutes":1}`, "{broken"} {
		id := []string{"null", "empty", "enabled", "malformed"}[i]
		// Legacy schema predates framework_images: seed historical rows with SQL,
		// not the current registration method whose invariant did not exist then.
		if _, err := db.Exec(`INSERT INTO containers(id,name,framework,status,config_json) VALUES(?,?,'codex','creating','{"model":"m"}')`, id, id); err != nil {
			t.Fatal(err)
		}
		if err := legacy.SetContainerStatus(ctx, id, "running"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE containers SET idle_policy_json=? WHERE id=?`, policy, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := legacy.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: "catalog", Framework: "codex", Name: "default", DataJSON: `{"model":"m"}`}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO sessions(id,container_id,status,thread_id) VALUES('session','enabled','running','native-thread')`); err != nil {
		t.Fatal(err)
	}
	audit := &audit.AuditLog{ID: "historic", Who: "system", Action: "container.idle.blocked", Target: "container:enabled", DetailJSON: `{"field":"turns"}`}
	if err := legacy.AppendAuditLog(ctx, audit); err != nil {
		t.Fatal(err)
	}
	before, err := legacy.ListContainers(ctx)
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
	assertNoIdleColumn(t, upgraded.db)
	after, err := upgraded.ListContainers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("container metadata changed: before=%+v after=%+v", before, after)
	}
	var retained int
	for _, query := range []string{
		`SELECT count(*) FROM catalog_profiles WHERE id='catalog' AND data_json='{"model":"m"}'`,
		`SELECT count(*) FROM audit_logs WHERE id='historic' AND action='container.idle.blocked' AND detail_json='{"field":"turns"}'`,
	} {
		if err := upgraded.db.QueryRow(query).Scan(&retained); err != nil {
			t.Fatal(err)
		}
		if retained != 1 {
			t.Fatalf("retained data changed: %s", query)
		}
	}
	if err := goose.DownTo(upgraded.db, "migrations", 8); err != nil {
		t.Fatal(err)
	}
	var policies int
	if err := upgraded.db.QueryRow(`SELECT count(*) FROM containers WHERE idle_policy_json IS NOT NULL`).Scan(&policies); err != nil {
		t.Fatal(err)
	}
	if policies != 0 {
		t.Fatal("Down must not restore deleted policies")
	}
	if err := goose.Up(upgraded.db, "migrations"); err != nil {
		t.Fatal(err)
	}
	assertNoIdleColumn(t, upgraded.db)
}

func TestIdleRetirementMigrationFailureDoesNotAdvance(t *testing.T) {
	path, db := idleLegacyDB(t)
	// SQLite refuses DROP COLUMN when a dependent view would become invalid.
	if _, err := db.Exec(`CREATE VIEW idle_dependency AS SELECT idle_policy_json FROM containers`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO containers(id,name,framework,status,idle_policy_json) VALUES('enabled','enabled','codex','running','{"exempt":false,"idleForMinutes":1}')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(context.Background(), path); err == nil {
		s.Close()
		t.Fatal("migration should fail closed")
	}
	check, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	version, err := goose.GetDBVersion(check)
	if err != nil {
		t.Fatal(err)
	}
	if version != 8 {
		t.Fatalf("failed migration advanced to %d", version)
	}
	var policy string
	if err := check.QueryRow(`SELECT idle_policy_json FROM containers WHERE id='enabled'`).Scan(&policy); err != nil {
		t.Fatal(err)
	}
	if policy != `{"exempt":false,"idleForMinutes":1}` {
		t.Fatalf("failed migration lost policy: %s", policy)
	}
}
