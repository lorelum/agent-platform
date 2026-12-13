package sqlite

import (
	"context"
	"database/sql"
	environment "github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/pressly/goose/v3"
	"path/filepath"
	"testing"
)

func TestSessionsRetiredThroughProductionOpen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	goose.SetBaseFS(migrationsFS)
	if err := goose.SetDialect("sqlite"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, "migrations", 9); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO catalog_profiles(id,framework,name,data_json) VALUES('p','codex','profile','{}')`,
		`INSERT INTO containers(id,name,framework,status,catalog_profile_id,k8s_refs_json) VALUES('c','different-name','codex','released','p','{"complete":true,"source":"adopted","deployment":"original"}')`,
		`INSERT INTO audit_logs(id,who,action,target,detail_json) VALUES('a','admin','session.error','c','{}')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for _, state := range []string{"pending", "running", "completed", "failed"} {
		if _, err := db.Exec(`INSERT INTO sessions(id,container_id,status,thread_id) VALUES(?,?,?,?)`, state, "c", state, "native-"+state); err != nil {
			t.Fatal(err)
		}
	}
	rollbackPath := filepath.Join(t.TempDir(), "rollback.db")
	if _, err := db.Exec(`VACUUM INTO ?`, rollbackPath); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	assertNoSessions(t, store.db)
	c, err := store.GetContainer(ctx, "c")
	if err != nil || c.Name != "different-name" || c.Status != "released" || c.CatalogProfileID != "p" || c.K8sRefsJSON != `{"complete":true,"source":"adopted","deployment":"original"}` {
		t.Fatalf("metadata changed: %+v %v", c, err)
	}
	for _, table := range []string{"catalog_profiles", "audit_logs"} {
		var n int
		if err := store.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s changed: %d %v", table, n, err)
		}
	}
	rollback, err := sql.Open("sqlite", rollbackPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rollback.Close()
	if err := goose.UpTo(rollback, "migrations", 10); err != nil {
		t.Fatal(err)
	}
	if err := goose.DownTo(rollback, "migrations", 9); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := rollback.QueryRow(`SELECT count(*) FROM sessions`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("Down must only restore empty schema: %d %v", n, err)
	}
	if err := goose.UpTo(rollback, "migrations", 10); err != nil {
		t.Fatal(err)
	}
	assertNoSessions(t, rollback)
}
func assertNoSessions(t *testing.T, db *sql.DB) {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='sessions'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("sessions still exists: %d %v", n, err)
	}
}
func TestWakeCASRequiresReleasedAndPreparesNotRuns(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	for _, status := range []string{"creating", "running", "failed", "released", "deleting"} {
		if err := s.RegisterEnvironment(ctx, &environment.Container{ID: status, Name: status, Framework: "codex", Status: status}); err != nil {
			t.Fatal(err)
		}
		ok, err := s.ConditionalWake(ctx, status)
		if err != nil || ok != (status == "released") {
			t.Fatalf("%s: %v %v", status, ok, err)
		}
		c, err := s.GetContainer(ctx, status)
		if err != nil {
			t.Fatal(err)
		}
		want := status
		if status == "released" {
			want = "creating"
		}
		if c.Status != want {
			t.Fatalf("%s got %s want %s", status, c.Status, want)
		}
	}
}

func TestRetireSessionsFailureKeepsVersionAndData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blocked.db")
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	goose.SetBaseFS(migrationsFS)
	if err := goose.SetDialect("sqlite"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, "migrations", 9); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO containers(id,name,framework,status) VALUES('c','worker','codex','running')`,
		`INSERT INTO sessions(id,container_id,status) VALUES('s','c','running')`,
		`CREATE TABLE migration_blocker(session_id TEXT REFERENCES sessions(id))`,
		`INSERT INTO migration_blocker VALUES('s')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if s, err := Open(context.Background(), path); err == nil {
		s.Close()
		t.Fatal("expected FK failure to prevent DROP")
	}
	var version int
	if err := db.QueryRow(`SELECT max(version_id) FROM goose_db_version WHERE is_applied=1`).Scan(&version); err != nil || version != 9 {
		t.Fatalf("failed migration advanced: %d %v", version, err)
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM sessions WHERE id='s'`).Scan(&status); err != nil || status != "running" {
		t.Fatalf("failed migration lost data: %s %v", status, err)
	}
}
