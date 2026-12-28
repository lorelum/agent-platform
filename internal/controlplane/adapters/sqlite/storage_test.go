package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	agentconfig "github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	environment "github.com/lorelum/agent-platform/internal/controlplane/environment"
	apperr "github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	audit "github.com/lorelum/agent-platform/internal/controlplane/support/audit"
	secretpolicy "github.com/lorelum/agent-platform/internal/controlplane/support/secretpolicy"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Cache only closed schema bytes; each test keeps its own writable database.
var sqliteFixtureSchema = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "agent-platform-sqlite-fixture-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "test.db")
	store, err := Open(context.Background(), path)
	if err != nil {
		return nil, err
	}
	// Closing the final connection checkpoints WAL before reading the main file.
	if err := store.Close(); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
})

func openTestStoreAt(t *testing.T, dbPath string) *Store {
	t.Helper()
	schema, err := sqliteFixtureSchema()
	if err != nil {
		t.Fatalf("prepare test DB schema: %v", err)
	}
	if err := os.WriteFile(dbPath, schema, 0600); err != nil {
		t.Fatalf("write test DB schema: %v", err)
	}
	s, err := Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("Open test DB: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s := openTestStoreAt(t, filepath.Join(t.TempDir(), "test.db"))
	if err := s.SetResidentCandidate(context.Background(), environment.ResidentCombination{
		Base:   environment.ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: "baseline-v2.15"},
		Agents: map[string]environment.ResidentImage{"codex": {Repository: "ghcr.io/example/codex-assets", Tag: "baseline-v2.15"}},
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

func prepareLegacyDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(context.Background(), query, args...); err != nil {
			t.Fatalf("legacy SQL %q: %v", query, err)
		}
	}
	exec(`CREATE TABLE agents (
        id TEXT PRIMARY KEY, name TEXT NOT NULL, framework TEXT NOT NULL,
        status TEXT NOT NULL DEFAULT 'created', k8s_worker TEXT,
        created_at TEXT NOT NULL DEFAULT (datetime('now')),
        updated_at TEXT NOT NULL DEFAULT (datetime('now'))
    )`)
	exec(`CREATE TABLE sessions (
        id TEXT PRIMARY KEY, agent_id TEXT NOT NULL REFERENCES agents(id),
        status TEXT NOT NULL DEFAULT 'pending', thread_id TEXT,
        created_at TEXT NOT NULL DEFAULT (datetime('now')),
        updated_at TEXT NOT NULL DEFAULT (datetime('now'))
    )`)
	exec(`CREATE INDEX idx_sessions_agent ON sessions(agent_id)`)
	exec(`CREATE TABLE skills (
        id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, description TEXT,
        source TEXT, enabled INTEGER NOT NULL DEFAULT 1,
        created_at TEXT NOT NULL DEFAULT (datetime('now'))
    )`)
	exec(`CREATE TABLE goose_db_version (
        id INTEGER PRIMARY KEY AUTOINCREMENT,
        version_id INTEGER NOT NULL,
        is_applied INTEGER NOT NULL,
        tstamp TIMESTAMP DEFAULT (datetime('now'))
    )`)
	exec(`INSERT INTO goose_db_version (version_id, is_applied) VALUES (1, 1)`)
	return db
}

func TestOpenAndMigrate(t *testing.T) {
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open fresh test DB: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for _, table := range []string{"containers", "catalog_profiles", "audit_logs", "skills"} {
		var count int
		if err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil {
			t.Fatalf("table %s: %v", table, err)
		}
		if count != 1 {
			t.Errorf("table %s missing", table)
		}
	}
	for _, table := range []string{"agents", "tasks"} {
		var count int
		if err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil {
			t.Fatalf("legacy table %s: %v", table, err)
		}
		if count != 0 {
			t.Errorf("legacy table %s still exists", table)
		}
	}
	assertCurrentSkillsMigration(t, s)
}

func TestLegacyMigrationWithData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	legacy := prepareLegacyDB(t, path)
	ctx := context.Background()
	agents := []struct{ id, name, framework, status, worker string }{
		{"c-created", "worker-created", "codex", "created", "deploy-created"},
		{"c-running", "worker-running", "omp", "running", "deploy-running"},
		{"c-stopped", "worker-stopped", "codex", "stopped", ""},
		{"c-recycled", "worker-recycled", "opencode", "recycled", "deploy-recycled"},
	}
	for _, a := range agents {
		if _, err := legacy.ExecContext(ctx, `INSERT INTO agents (id,name,framework,status,k8s_worker) VALUES (?,?,?,?,?)`, a.id, a.name, a.framework, a.status, a.worker); err != nil {
			t.Fatal(err)
		}
		if _, err := legacy.ExecContext(ctx, `INSERT INTO sessions (id,agent_id,status,thread_id) VALUES (?,?,?,?)`, "s-"+a.id, a.id, "pending", "thread-"+a.id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := legacy.ExecContext(ctx, `INSERT INTO skills (id,name) VALUES ('skill-1','demo')`); err != nil {
		t.Fatal(err)
	}
	_ = legacy.Close()

	s, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer s.Close()
	containers, err := s.ListContainers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(containers) != len(agents) {
		t.Fatalf("containers=%d, want %d", len(containers), len(agents))
	}
	wantStatus := map[string]string{"c-created": "creating", "c-running": "running", "c-stopped": "released", "c-recycled": "released"}
	for _, c := range containers {
		if c.Status != wantStatus[c.ID] {
			t.Errorf("container %s status=%q", c.ID, c.Status)
		}
		if c.ID == "c-stopped" && c.K8sRefsJSON != "" {
			t.Errorf("empty k8s_worker should stay NULL, got %q", c.K8sRefsJSON)
		}
		if c.K8sRefsJSON != "" {
			var refs environment.K8sRefs
			if err := json.Unmarshal([]byte(c.K8sRefsJSON), &refs); err != nil {
				t.Fatalf("refs %s: %v", c.ID, err)
			}
			if refs.Complete || refs.Source != "v1-migration" {
				t.Errorf("partial refs %s=%+v", c.ID, refs)
			}
		}
	}
	assertCurrentSkillsMigration(t, s)
}

func assertCurrentSkillsMigration(t *testing.T, s *Store) {
	t.Helper()
	for _, column := range []struct {
		name string
		want int
	}{
		{"id", 1}, {"name", 1}, {"directory", 1}, {"revision", 1},
		{"digest", 1}, {"source_json", 1}, {"content", 1},
		{"description", 0}, {"source", 0}, {"enabled", 0},
	} {
		var count int
		if err := s.db.QueryRow(`SELECT count(*) FROM pragma_table_info('skills') WHERE name=?`, column.name).Scan(&count); err != nil {
			t.Fatalf("check current skills column %s: %v", column.name, err)
		}
		if count != column.want {
			t.Errorf("current skills column %s count=%d, want %d", column.name, count, column.want)
		}
	}
	var legacyRows int
	if err := s.db.QueryRow(`SELECT count(*) FROM skills WHERE id=? OR name=?`, "skill-1", "demo").Scan(&legacyRows); err != nil {
		t.Fatalf("check retired skill data: %v", err)
	}
	if legacyRows != 0 {
		t.Errorf("retired skill-1/demo leaked into current skills library: rows=%d", legacyRows)
	}
}

func TestLegacyMigrationRejectsUnknownStatusAndPreservesData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unknown.db")
	legacy := prepareLegacyDB(t, path)
	if _, err := legacy.Exec(`INSERT INTO agents (id,name,framework,status) VALUES ('a1','worker','codex','mystery')`); err != nil {
		t.Fatal(err)
	}
	_ = legacy.Close()
	if _, err := Open(context.Background(), path); err == nil {
		t.Fatal("unknown status should fail migration")
	}
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM agents WHERE id='a1'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatal("failed migration must preserve legacy data")
	}
}

func TestLegacyMigrationRejectsDuplicateName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "duplicate.db")
	legacy := prepareLegacyDB(t, path)
	for _, id := range []string{"a1", "a2"} {
		if _, err := legacy.Exec(`INSERT INTO agents (id,name,framework,status) VALUES (?, 'worker', 'codex', 'created')`, id); err != nil {
			t.Fatal(err)
		}
	}
	_ = legacy.Close()
	if _, err := Open(context.Background(), path); err == nil {
		t.Fatal("duplicate name should fail migration")
	}
}

func TestContainerCRUDAndConflicts(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	c := &environment.Container{ID: "c1", Name: "worker-1", Framework: "codex", ResourcesJSON: `{"requests":{"cpu":"1"}}`, ConfigJSON: `{"max_tokens":128}`}
	if err := s.RegisterEnvironment(ctx, c); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetContainer(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "creating" || got.Name != c.Name {
		t.Fatalf("container=%+v", got)
	}
	if err := s.RegisterEnvironment(ctx, &environment.Container{ID: "c2", Name: "worker-1", Framework: "omp"}); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("duplicate name err=%v", err)
	}
	if err := s.SetContainerStatus(ctx, "c1", "running"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetContainerStatus(ctx, "nope", "running"); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("not found err=%v", err)
	}
	refs := environment.K8sRefs{Deployment: "deploy-1", Complete: true, Source: "adopt"}
	if err := s.SetK8sRefs(ctx, "c1", refs); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListContainers(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("list=%+v err=%v", list, err)
	}
}

func TestPaseoLifecycleVersionsSurviveStoreReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "paseo.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	epoch, err := s.NextPaseoEpoch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	worker := &environment.Container{ID: "paseo-worker", Name: "paseo-worker", Framework: "codex", Status: "running"}
	if err := s.RegisterEnvironment(ctx, worker); err != nil {
		t.Fatal(err)
	}
	before, err := s.GetContainer(ctx, worker.ID)
	if err != nil || before.Status != "running" {
		t.Fatalf("before release = %+v: %v", before, err)
	}
	if changed, err := s.ConditionalRelease(ctx, worker.ID); err != nil || !changed {
		t.Fatalf("release changed=%v err=%v", changed, err)
	}
	if changed, err := s.ConditionalWake(ctx, worker.ID); err != nil || !changed {
		t.Fatalf("wake changed=%v err=%v", changed, err)
	}
	if err := s.SetContainerStatus(ctx, worker.ID, "running"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	after, err := reopened.GetContainer(ctx, worker.ID)
	if err != nil || after.Status != before.Status || after.PaseoRevision != before.PaseoRevision+3 {
		t.Fatalf("version after Release/Wake = %+v, before = %+v: %v", after, before, err)
	}
	if nextEpoch, err := reopened.NextPaseoEpoch(ctx); err != nil || nextEpoch != epoch+1 {
		t.Fatalf("epoch after reopen = %d, before = %d: %v", nextEpoch, epoch, err)
	}
}

func TestDesiredConfigAndJSONValidation(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if err := s.RegisterEnvironment(ctx, &environment.Container{ID: "c1", Name: "worker-1", Framework: "codex"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterEnvironment(ctx, &environment.Container{ID: "c-secret", Name: "worker-secret", Framework: "codex", ConfigJSON: `{"token":"must-not-store"}`}); err == nil {
		t.Fatal("sensitive config key should fail")
	}
	cfg := environment.DesiredConfig(`{"model":"model-a","effort":"high","context_window":8192,"max_tokens":128}`)
	revision, err := s.SetDesiredConfigIfRevision(ctx, "c1", 0, cfg)
	if err != nil || revision != 1 {
		t.Fatalf("revision=%d err=%v", revision, err)
	}
	got, revision, err := s.GetDesiredConfig(ctx, "c1")
	if err != nil || revision != 1 || string(got) != string(cfg) {
		t.Fatalf("config=%+v revision=%d err=%v", got, revision, err)
	}
	if _, err := environment.ParseDesiredConfig([]byte(`{"model":"x","api_key":"bad"}`)); err == nil {
		t.Fatal("unknown sensitive desired field should fail")
	}
	for _, raw := range []string{
		`{"credential":"sk-real-secret"}`,
		`{"endpoint":"https://provider.example/v1?key=real-secret"}`,
		`{"header":"Bearer real-secret"}`,
	} {
		if _, err := environment.ParseDesiredConfig([]byte(raw)); err == nil {
			t.Fatalf("credential-like value should fail: %s", raw)
		}
	}
	if _, err := environment.ParseDesiredConfig([]byte(`{"max_tokens":128,"token_budget":256,"input_tokens":1,"output_tokens":2}`)); err != nil {
		t.Fatalf("legal token budget fields should pass: %v", err)
	}
	if _, err := environment.ParseResourceSpec([]byte(`{"requests":{"cpu":"1"},"foo":"bar"}`)); err == nil {
		t.Fatal("unknown resource field should fail")
	}
	if err := s.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: "p1", Framework: "codex", Name: "default", DataJSON: `{"max_tokens":128,"token_budget":256}`}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: "p2", Framework: "codex", Name: "default", DataJSON: `{}`}); !errors.Is(err, apperr.ErrNameConflict) || !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("framework/name conflict err=%v", err)
	}
	if err := s.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: "p1", Framework: "omp", Name: "default", DataJSON: `{}`}); !errors.Is(err, apperr.ErrConflict) || errors.Is(err, apperr.ErrNameConflict) {
		t.Fatalf("id conflict err=%v", err)
	}
	if err := s.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: "rename", Framework: "codex", Name: "other", DataJSON: `{}`}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateCatalogProfile(ctx, "rename", &agentconfig.CatalogProfile{ID: "rename", Framework: "codex", Name: "default", DataJSON: `{}`}); !errors.Is(err, apperr.ErrNameConflict) {
		t.Fatalf("rename conflict err=%v", err)
	}
	if unchanged, err := s.GetCatalogProfile(ctx, "rename"); err != nil || unchanged.Name != "other" {
		t.Fatalf("rejected rename changed profile=%+v err=%v", unchanged, err)
	}
	if err := s.UpdateCatalogProfile(ctx, "p1", &agentconfig.CatalogProfile{ID: "p1", Framework: "omp", Name: "default", DataJSON: `{"model":"m"}`}); err != nil {
		t.Fatal(err)
	}
	updated, err := s.GetCatalogProfile(ctx, "p1")
	if err != nil || updated.Framework != "omp" || updated.DataJSON != `{"model":"m"}` {
		t.Fatalf("updated profile=%+v err=%v", updated, err)
	}
	if err := s.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: "p2", Framework: "codex", Name: "bad", DataJSON: `{"token":"secret"}`}); err == nil {
		t.Fatal("exact sensitive token key should fail")
	}
	if err := s.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: "p3", Framework: "codex", Name: "bad-format", DataJSON: `{"api-key":"secret"}`}); err == nil {
		t.Fatal("normalized sensitive api-key should fail")
	}
	if err := s.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: "p4", Framework: "codex", Name: "large", DataJSON: `{"value":"` + strings.Repeat("x", secretpolicy.MaxJSONBytes) + `"}`}); err == nil {
		t.Fatal("oversize JSON should fail")
	}
	if err := s.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: "p5", Framework: "codex", Name: "scalar", DataJSON: `true`}); !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("scalar data err=%v", err)
	}
	// upstreamAlias（#146 / ADR 0010）：可空列往返 + 形状校验 + 解除关联
	if err := s.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: "p-alias", Framework: "codex", Name: "bound", DataJSON: `{}`, UpstreamAlias: "corp"}); err != nil {
		t.Fatal(err)
	}
	bound, err := s.GetCatalogProfile(ctx, "p-alias")
	if err != nil || bound.UpstreamAlias != "corp" {
		t.Fatalf("alias 往返失败: %+v err=%v", bound, err)
	}
	if err := s.UpdateCatalogProfile(ctx, "p-alias", &agentconfig.CatalogProfile{ID: "p-alias", Framework: "codex", Name: "bound", DataJSON: `{}`, UpstreamAlias: ""}); err != nil {
		t.Fatal(err)
	}
	unbound, err := s.GetCatalogProfile(ctx, "p-alias")
	if err != nil || unbound.UpstreamAlias != "" {
		t.Fatalf("解除关联后 alias 应为空: %+v err=%v", unbound, err)
	}
	if err := s.UpdateCatalogProfile(ctx, "p-alias", &agentconfig.CatalogProfile{ID: "p-alias", Framework: "codex", Name: "bound", DataJSON: `{}`, UpstreamAlias: "Corp"}); !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("大写别名应被拒: err=%v", err)
	}
	if err := s.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: "p-bad-alias", Framework: "codex", Name: "bad-alias", DataJSON: `{}`, UpstreamAlias: "-x"}); !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("中划线开头别名应被拒: err=%v", err)
	}
	listed, err := s.ListCatalogProfiles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range listed {
		if p.ID == "p-alias" {
			found = p.UpstreamAlias == ""
		}
	}
	if !found {
		t.Fatalf("列表未反映解除关联后的 alias: %+v", listed)
	}
	if err := s.CreateCatalogProfile(ctx, &agentconfig.CatalogProfile{ID: "p-ref", Framework: "codex", Name: "referenced", DataJSON: `{}`}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterEnvironment(ctx, &environment.Container{ID: "c-profile", Name: "profile-worker", Framework: "codex", CatalogProfileID: "p-ref"}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteCatalogProfile(ctx, "p-ref"); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("referenced profile delete err=%v", err)
	}
	if err := s.DeleteCatalogProfile(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetCatalogProfile(ctx, "p1"); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("deleted profile err=%v", err)
	}
}

func TestContainerPagination(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	for _, id := range []string{"c1", "c2", "c3"} {
		if err := s.RegisterEnvironment(ctx, &environment.Container{ID: id, Name: id, Framework: "codex"}); err != nil {
			t.Fatal(err)
		}
	}
	first, err := s.ListContainersPageFiltered(ctx, environment.ContainerListFilter{}, "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Items) != 2 || first.NextPageToken == "" {
		t.Fatalf("first page=%+v", first)
	}
	second, err := s.ListContainersPageFiltered(ctx, environment.ContainerListFilter{}, first.NextPageToken, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Items) != 1 || second.NextPageToken != "" || second.Items[0].ID == first.Items[0].ID || second.Items[0].ID == first.Items[1].ID {
		t.Fatalf("second page=%+v", second)
	}
	if _, err := s.ListContainersPageFiltered(ctx, environment.ContainerListFilter{}, "not-a-valid-cursor", 2); !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("invalid cursor err=%v", err)
	}
	if _, err := s.ListContainersPageFiltered(ctx, environment.ContainerListFilter{}, "", environment.MaxContainerPageSize+1); !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("invalid page size err=%v", err)
	}
}

func TestContainerPaginationFilters(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	refs := func(agents ...string) string {
		combination := environment.ResidentCombination{Agents: make(map[string]environment.ResidentImage, len(agents))}
		for _, agent := range agents {
			combination.Agents[agent] = environment.ResidentImage{Repository: "repo", Tag: "tag"}
		}
		raw, err := json.Marshal(environment.K8sRefs{Combination: &combination})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	for _, c := range []environment.Container{
		{ID: "c1", Name: "alpha-one", Framework: "omp", K8sRefsJSON: refs("codex")},
		{ID: "c2", Name: "beta-two", Framework: "omp", K8sRefsJSON: refs("codex", "omp")},
		{ID: "c3", Name: "alpha-three", Framework: "omp", K8sRefsJSON: refs("omp")},
	} {
		if err := s.RegisterEnvironment(ctx, &c); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetContainerFailure(ctx, "c3", environment.FailureReasonProvisionFailed); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		filter environment.ContainerListFilter
		want   []string
	}{
		{"query", environment.ContainerListFilter{Query: "ALPHA"}, []string{"c1", "c3"}},
		{"agent", environment.ContainerListFilter{Agent: "omp"}, []string{"c2", "c3"}},
		{"status", environment.ContainerListFilter{Status: "failed"}, []string{"c3"}},
		{"combined", environment.ContainerListFilter{Query: "alpha", Agent: "omp"}, []string{"c3"}},
	}
	for _, tc := range cases {
		page, err := s.ListContainersPageFiltered(ctx, tc.filter, "", 10)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		got := make([]string, 0, len(page.Items))
		for _, item := range page.Items {
			got = append(got, item.ID)
		}
		if len(got) != len(tc.want) {
			t.Fatalf("%s ids=%v want=%v", tc.name, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("%s ids=%v want=%v", tc.name, got, tc.want)
			}
		}
	}

	first, err := s.ListContainersPageFiltered(ctx, environment.ContainerListFilter{Query: "alpha"}, "", 1)
	if err != nil || len(first.Items) != 1 || first.Items[0].ID != "c1" || first.NextPageToken == "" {
		t.Fatalf("first filtered page=%+v err=%v", first, err)
	}
	second, err := s.ListContainersPageFiltered(ctx, environment.ContainerListFilter{Query: "alpha"}, first.NextPageToken, 1)
	if err != nil || len(second.Items) != 1 || second.Items[0].ID != "c3" || second.NextPageToken != "" {
		t.Fatalf("second filtered page=%+v err=%v", second, err)
	}
}

func TestDesiredConfigCAS(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if err := s.RegisterEnvironment(ctx, &environment.Container{ID: "c1", Name: "worker-1", Framework: "codex"}); err != nil {
		t.Fatal(err)
	}
	version, err := s.SetDesiredConfigIfRevision(ctx, "c1", 0, environment.DesiredConfig(`{"model":"a"}`))
	if err != nil || version != 1 {
		t.Fatalf("first CAS version=%d err=%v", version, err)
	}
	if _, err := s.SetDesiredConfigIfRevision(ctx, "c1", 0, environment.DesiredConfig(`{"model":"stale"}`)); !errors.Is(err, apperr.ErrRevisionConflict) || !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("stale CAS err=%v", err)
	}
	cfg, version, err := s.GetDesiredConfig(ctx, "c1")
	if err != nil || version != 1 || string(cfg) != `{"model":"a"}` {
		t.Fatalf("after stale CAS cfg=%s version=%d err=%v", cfg, version, err)
	}
	if _, err := s.SetDesiredConfigIfRevision(ctx, "c1", 1, environment.DesiredConfig(`{"token":"blocked"}`)); err == nil {
		t.Fatal("invalid config should fail")
	}
	cfg, version, err = s.GetDesiredConfig(ctx, "c1")
	if err != nil || version != 1 || string(cfg) != `{"model":"a"}` {
		t.Fatalf("after invalid CAS cfg=%s version=%d err=%v", cfg, version, err)
	}
}

func TestAuditAppendOnlyAndSensitiveRejection(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "audit.db")
	legacy, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	migrations, err := migrationProvider(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.UpTo(ctx, 50); err != nil {
		t.Fatal(err)
	}
	// Reverse lexical IDs make the same-second completion depend on insertion
	// order. Historical audit rows also include events without an operation ID.
	if _, err := legacy.ExecContext(ctx, `INSERT INTO audit_logs(id,who,action,target,detail_json,created_at) VALUES
		('z-accepted','system',?1,'container:c1','{"operationId":"old"}','2025-01-01 00:00:00'),
		('a-completed','system',?2,'container:c1','{"operationId":"old"}','2025-01-01 00:00:00'),
		('new-accepted','system',?1,'container:c1','{"operationId":"new"}','2025-01-01 00:00:00'),
		('other-target','system',?3,'container:c2','{"operationId":"old"}','2025-01-01 00:00:00'),
		('no-operation','system',?3,'container:c1','{}','2025-01-01 00:00:00')`,
		agentconfig.CatalogAcceptedAction, agentconfig.CatalogActivatedAction, agentconfig.CatalogFailedAction); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if _, err := s.db.ExecContext(ctx, `UPDATE audit_logs SET action='tampered' WHERE id='a-completed'`); err == nil {
		t.Fatal("audit update should be rejected")
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM audit_logs WHERE id='a-completed'`); err == nil {
		t.Fatal("audit delete should be rejected")
	}
	if err := s.AppendAuditLog(ctx, &audit.AuditLog{ID: "log-2", Who: "system", Action: "update", Target: "c1", DetailJSON: `{"token":"must-not-store"}`}); err == nil {
		t.Fatal("sensitive audit detail should be rejected")
	}
	latest, found, err := s.LatestCatalogActivation(ctx, "c1")
	if err != nil || !found || latest.Action != agentconfig.CatalogFailedAction || latest.DetailJSON != `{}` {
		t.Fatalf("latest historical audit = %+v, found=%v, err=%v", latest, found, err)
	}
	old, found, err := s.LatestCatalogActivationByOperation(ctx, "c1", "old")
	if err != nil || !found || old.Action != agentconfig.CatalogActivatedAction || old.DetailJSON != `{"operationId":"old"}` {
		t.Fatalf("historical completion = %+v, found=%v, err=%v", old, found, err)
	}
	if _, found, err := s.LatestCatalogActivationByOperation(ctx, "c1", "unknown"); err != nil || found {
		t.Fatalf("unknown operation found=%v, err=%v", found, err)
	}
	if err := s.AppendAuditLog(ctx, &audit.AuditLog{ID: "new-completed", Who: "system", Action: agentconfig.CatalogActivatedAction, Target: "container:c1", DetailJSON: `{"operationId":"new"}`}); err != nil {
		t.Fatal(err)
	}
	latest, found, err = s.LatestCatalogActivation(ctx, "c1")
	if err != nil || !found || latest.Action != agentconfig.CatalogActivatedAction || latest.DetailJSON != `{"operationId":"new"}` {
		t.Fatalf("latest audit after append = %+v, found=%v, err=%v", latest, found, err)
	}
}

func TestSchemaHasNoSensitiveColumns(t *testing.T) {
	s := openTestStore(t)
	forbidden := map[string]struct{}{"api_key": {}, "apikey": {}, "secret": {}, "token": {}, "password": {}, "authorization": {}, "base_url": {}, "bearer": {}}
	for _, table := range []string{"containers", "catalog_profiles", "audit_logs"} {
		rows, err := s.db.Query(`PRAGMA table_info(` + table + `)`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var cid int
			var name, typ string
			var notnull, pk int
			var defaultValue sql.NullString
			if err := rows.Scan(&cid, &name, &typ, &notnull, &defaultValue, &pk); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			if _, ok := forbidden[strings.ToLower(name)]; ok {
				t.Errorf("sensitive column %s.%s", table, name)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
	}
}

func TestCreateContainerIdempotent(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	first := &environment.Container{ID: "ctr-idem-1", Name: "idem-worker", Framework: "codex", Status: "creating", ConfigJSON: `{}`}
	got, replay, err := s.CreateContainerIdempotent(ctx, &usecase.CreateEnvironmentInput{Container: *first, ResidentAgents: []string{"codex"}}, "key-1", "hash-1", 10)
	if err != nil || replay || got.ID != first.ID {
		t.Fatalf("first=%+v replay=%v err=%v", got, replay, err)
	}
	second := &environment.Container{ID: "ctr-idem-2", Name: "other-worker", Framework: "codex", Status: "creating", ConfigJSON: `{}`}
	got, replay, err = s.CreateContainerIdempotent(ctx, &usecase.CreateEnvironmentInput{Container: *second, ResidentAgents: []string{"codex"}}, "key-1", "hash-1", 10)
	if err != nil || !replay || got.ID != first.ID {
		t.Fatalf("replay=%+v replay=%v err=%v", got, replay, err)
	}
	if _, _, err := s.CreateContainerIdempotent(ctx, &usecase.CreateEnvironmentInput{Container: *second, ResidentAgents: []string{"codex"}}, "key-1", "different", 10); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("different request err=%v, want conflict", err)
	}
}

func TestCreateContainerLimitExcludesReleased(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	for _, c := range []*environment.Container{
		{ID: "ctr-active", Name: "active", Framework: "codex", Status: "creating"},
		{ID: "ctr-released", Name: "released", Framework: "codex", Status: "released"},
	} {
		if err := s.RegisterEnvironment(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.CreateContainerIdempotent(ctx, &usecase.CreateEnvironmentInput{Container: environment.Container{ID: "ctr-over", Name: "over", Framework: "codex"}, ResidentAgents: []string{"codex"}}, "", "", 1); !errors.Is(err, apperr.ErrLimit) {
		t.Fatalf("limit err=%v, want ErrLimit", err)
	}
}

func TestFailureReasonLifecycleAndRetry(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if err := s.RegisterEnvironment(ctx, &environment.Container{ID: "c-failed", Name: "failed-worker", Framework: "codex", Status: "failed"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetContainer(ctx, "c-failed")
	if err != nil || got.FailureReason != environment.FailureReasonProvisionFailed {
		t.Fatalf("default failure reason=%q err=%v", got.FailureReason, err)
	}
	if err := s.SetContainerFailure(ctx, "c-failed", environment.FailureReasonQuotaExceeded); err != nil {
		t.Fatal(err)
	}
	got, err = s.GetContainer(ctx, "c-failed")
	if err != nil || got.Status != "failed" || got.FailureReason != environment.FailureReasonQuotaExceeded {
		t.Fatalf("failure=%+v err=%v", got, err)
	}
	retried, err := s.RetryFailedContainer(ctx, "c-failed")
	if err != nil || !retried {
		t.Fatalf("retry=%v err=%v", retried, err)
	}
	got, err = s.GetContainer(ctx, "c-failed")
	if err != nil || got.Status != "creating" || got.FailureReason != "" {
		t.Fatalf("retried=%+v err=%v", got, err)
	}
	if err := s.SetContainerStatus(ctx, "c-failed", "running"); err != nil {
		t.Fatal(err)
	}
	if retried, err := s.RetryFailedContainer(ctx, "c-failed"); err != nil || retried {
		t.Fatalf("running retry=%v err=%v", retried, err)
	}
	if err := s.SetContainerFailure(ctx, "c-failed", "not-a-reason"); err == nil {
		t.Fatal("unknown failure reason should be rejected")
	}
}

// TestRetryFailedContainerCoversAllRetryableReasons 防白名单脱节（live 事故
// 2026-09-16：ready_timeout 在 reconciler 判定白名单、不在 storage CAS 白名单
// ——重试循环空转，容器永久 failed）。reconciler 与 CAS 共用
// RetryableFailureReasons 后，本测试保证切片里每个 reason 都能被 CAS 迁移。
func TestRetryFailedContainerCoversAllRetryableReasons(t *testing.T) {
	for _, reason := range environment.RetryableFailureReasons {
		s := openTestStore(t)
		ctx := context.Background()
		id := "c-retry-" + reason
		if err := s.RegisterEnvironment(ctx, &environment.Container{ID: id, Name: "n-" + reason, Framework: "codex", Status: "failed"}); err != nil {
			t.Fatal(err)
		}
		if err := s.SetContainerFailure(ctx, id, reason); err != nil {
			t.Fatalf("set failure %s: %v", reason, err)
		}
		retried, err := s.RetryFailedContainer(ctx, id)
		if err != nil || !retried {
			t.Fatalf("reason=%s retry=%v err=%v（CAS 白名单缺失该 reason）", reason, retried, err)
		}
		got, err := s.GetContainer(ctx, id)
		if err != nil || got.Status != "creating" || got.FailureReason != "" {
			t.Fatalf("reason=%s retried=%+v err=%v", reason, got, err)
		}
	}
}

// TestCreateContainerLimitExcludesDeletingTombstones deleting 行不占配额（#134
// live 事故：2 活 + 8 墓碑触发 409）。deleting 为瞬态（purge 执行中/失败残留，
// ADR 0013——行随 purge 删除），集群对象已删、零资源占用；released（已缩容）
// 同不计数；creating/running/failed 占真实容量。
func TestCreateContainerLimitExcludesDeletingTombstones(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	for i := 0; i < 8; i++ {
		if err := s.RegisterEnvironment(ctx, &environment.Container{ID: fmt.Sprintf("ctr-tomb-%02d", i), Name: fmt.Sprintf("tomb-%02d", i), Framework: "codex", Status: "deleting"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []*environment.Container{
		{ID: "ctr-live1", Name: "live1", Framework: "codex", Status: "running"},
		{ID: "ctr-live2", Name: "live2", Framework: "codex", Status: "failed"},
		{ID: "ctr-released", Name: "released", Framework: "codex", Status: "released"},
	} {
		if err := s.RegisterEnvironment(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	// 活容量 2：第 3 个活容器应触顶
	if _, _, err := s.CreateContainerIdempotent(ctx, &usecase.CreateEnvironmentInput{Container: environment.Container{ID: "ctr-ok", Name: "ok", Framework: "codex"}, ResidentAgents: []string{"codex"}}, "", "", 2); !errors.Is(err, apperr.ErrLimit) {
		t.Fatalf("第 3 个活容器应 ErrLimit, got %v", err)
	}
	// 配额放宽到 3 应成功——墓碑与 released 不占位（live 事故点：修复前 8 墓碑被计入，此处 ErrLimit）
	if _, _, err := s.CreateContainerIdempotent(ctx, &usecase.CreateEnvironmentInput{Container: environment.Container{ID: "ctr-ok", Name: "ok", Framework: "codex"}, ResidentAgents: []string{"codex"}}, "", "", 3); err != nil {
		t.Fatalf("墓碑/released 不应占配额（max=3 应成功）: %v", err)
	}
}

// TestDeleteContainer removes the row, preserves audit history and frees its name.
func TestDeleteContainer(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if err := s.RegisterEnvironment(ctx, &environment.Container{ID: "ctr-del", Name: "del-worker", Framework: "codex", Status: "released"}); err != nil {
		t.Fatal(err)
	}
	// 容器历史审计（target 为字符串，非 FK）
	if err := s.AppendAuditLog(ctx, &audit.AuditLog{ID: "audit-del", Who: "admin", Action: "container.purge.completed", Target: "container:ctr-del", DetailJSON: `{"ok":true}`}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteContainer(ctx, "ctr-del"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetContainer(ctx, "ctr-del"); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("容器行应已删除: %v", err)
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE target = ?`, "container:ctr-del").Scan(&count); err != nil || count != 1 {
		t.Fatalf("容器删除后审计应保留（audit_logs 无 FK），count=%d err=%v", count, err)
	}
	// 幂等语义：行已不存在 → ErrNotFound
	if err := s.DeleteContainer(ctx, "ctr-del"); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("重复删除应返回 ErrNotFound: %v", err)
	}
	// 名字释放：同名新建不再撞 containers.name UNIQUE
	if err := s.RegisterEnvironment(ctx, &environment.Container{ID: "ctr-del-2", Name: "del-worker", Framework: "codex", Status: "creating"}); err != nil {
		t.Fatalf("删除后名字应可复用: %v", err)
	}
}

// TestLatestCatalogActivation（#174）：激活链审计回读——最新事件定状态，
// 无记录 found=false；同秒多行按插入序（rowid）取最新；他容器审计不干扰。
func TestLatestCatalogActivation(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	if _, found, err := s.LatestCatalogActivation(ctx, "ctr-x"); err != nil || found {
		t.Fatalf("无记录期望 found=false，got %v err=%v", found, err)
	}
	put := func(id, action, detail, target string) {
		t.Helper()
		if err := s.AppendAuditLog(ctx, &audit.AuditLog{ID: id, Who: "admin", Action: action, Target: target, DetailJSON: detail}); err != nil {
			t.Fatal(err)
		}
	}
	put("a1", "container.catalog.accepted", `{"profile":"prof-1"}`, "container:ctr-x")
	rec, found, err := s.LatestCatalogActivation(ctx, "ctr-x")
	if err != nil || !found || rec.Action != "container.catalog.accepted" {
		t.Fatalf("accepted 期望最新，got %+v found=%v err=%v", rec, found, err)
	}
	// 同秒内追加终态 → rowid 定序取 activated（created_at 秒级分辨率不区分先后）
	put("a2", "container.catalog.activated", `{"profile":"prof-1","mode":"in-pod","restarted":true}`, "container:ctr-x")
	rec, found, err = s.LatestCatalogActivation(ctx, "ctr-x")
	if err != nil || !found || rec.Action != "container.catalog.activated" || rec.DetailJSON == "" || rec.CreatedAt == "" {
		t.Fatalf("activated 期望最新，got %+v found=%v err=%v", rec, found, err)
	}
	// 他容器 / 非激活链审计不干扰
	put("a3", "container.catalog.accepted", `{}`, "container:ctr-y")
	put("a4", "container.restart", `{}`, "container:ctr-x")
	rec, _, err = s.LatestCatalogActivation(ctx, "ctr-x")
	if err != nil || rec.Action != "container.catalog.activated" {
		t.Fatalf("无关审计不应干扰: %+v err=%v", rec, err)
	}
}
