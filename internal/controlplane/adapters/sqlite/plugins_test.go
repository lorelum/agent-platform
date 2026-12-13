package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/plugins"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/pressly/goose/v3"
)

type pluginLibraryEnvironment struct {
	locked          bool
	beforeLock      func() error
	extendedInstall bool
}

func (e *pluginLibraryEnvironment) WaitLock(context.Context, string) (func(), error) {
	if e.beforeLock != nil {
		if err := e.beforeLock(); err != nil {
			return nil, err
		}
	}
	e.locked = true
	return func() { e.locked = false }, nil
}
func (e *pluginLibraryEnvironment) MCPFacts(context.Context, string) (mcp.Facts, error) {
	return mcp.Facts{Running: true, Agents: map[string]bool{"codex": true, "omp": true}, ExtendedPluginInstall: e.extendedInstall}, nil
}

type pluginLibraryRuntime struct {
	call func(context.Context, string, string, any) (json.RawMessage, error)
}

func (r pluginLibraryRuntime) Call(c context.Context, id, method string, req any) (json.RawMessage, error) {
	return r.call(c, id, method, req)
}

func TestPluginLibraryPersistenceIsIndependentOfWorker(t *testing.T) {
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "plugins.db")
	legacy, err := sql.Open("sqlite", db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	goose.SetBaseFS(migrationsFS)
	if err := goose.SetDialect("sqlite"); err != nil {
		t.Fatal(err)
	}
	// Seed v24 directly: the private-owner cutover cannot be undone to manufacture history.
	if err := goose.UpTo(legacy, "migrations", 24); err != nil {
		t.Fatal(err)
	}
	store := &Store{db: legacy}
	service := plugins.New(nil, nil)
	fetch := func(context.Context, string, string) ([]skills.File, skills.Source, error) {
		return []skills.File{{Path: ".agents/plugins/marketplace.json", Data: []byte(`{"name":"native","plugins":[{"name":"probe","source":{"source":"local","path":"./plugins/probe"},"policy":{"installation":"AVAILABLE","authentication":"ON_INSTALL"}}]}`)}}, skills.Source{Commit: strings.Repeat("a", 40)}, nil
	}
	service.ConfigureLibrary(store, fetch)
	source := plugins.LibrarySource{ID: "legacy-source", Agent: "codex", URL: "https://github.com/example/catalog", Name: "native", Commit: strings.Repeat("a", 40), Revision: 1, Plugins: []plugins.Entry{{ID: "probe@native", Name: "probe"}}}
	raw, err := json.Marshal(source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO plugin_sources(id,agent,revision,document) VALUES(?,?,?,?)`, source.ID, source.Agent, source.Revision, string(raw)); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	env := &pluginLibraryEnvironment{}
	calls := 0
	service = plugins.New(pluginLibraryRuntime{call: func(c context.Context, id, method string, req any) (json.RawMessage, error) {
		calls++
		if !env.locked {
			t.Fatal("installation bypassed the environment operation lock")
		}
		return json.RawMessage(`{"status":"partial","native":"succeeded","persistence":"unknown","effect":"new-session","reason":"ordinary-state-persistence-unconfirmed"}`), nil
	}}, env)
	service.ConfigureLibrary(store, fetch)
	items, err := service.Sources(ctx, "codex")
	if err != nil || len(items) != 1 || items[0].ID != source.ID || items[0].Commit != source.Commit || len(items[0].Plugins) != 1 || items[0].Plugins[0].ID != "probe@native" {
		t.Fatalf("catalog lost on reopen: %+v %v", items, err)
	}
	if _, err = service.Install(ctx, "worker", "omp", source.ID, "probe", true, nil); err == nil || calls != 0 {
		t.Fatal("cross-agent entry dispatched")
	}
	if _, err = service.Install(ctx, "worker", "codex", source.ID, "probe", true, nil); err != nil || calls != 1 {
		t.Fatalf("explicit application did not reach worker: %v", err)
	}
	if err = service.RemoveEntry(ctx, source.ID, "probe", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetPluginSource(ctx, source.ID); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("last entry left an empty source: %v", err)
	}
	recreated, err := service.AddSource(ctx, "codex", "https://github.com/EXAMPLE/CATALOG.git")
	if err != nil {
		t.Fatal(err)
	}
	if recreated.ID == source.ID {
		t.Fatal("recreated source reused deleted identity")
	}
	refreshed, err := service.AddSource(ctx, "codex", "https://github.com/example/catalog")
	if err != nil || refreshed.ID != recreated.ID || refreshed.Revision != 2 {
		t.Fatalf("same repository did not refresh its identity and revision: %+v %v", refreshed, err)
	}
	if err := service.RemoveEntry(ctx, refreshed.ID, "probe", 1); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("confirmation from before rediscovery removed the refreshed source: %v", err)
	}
	if err := service.RemoveEntry(ctx, source.ID, "probe", 1); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("stale entry confirmation accepted: %v", err)
	}
	saved, err := store.GetPluginSource(ctx, recreated.ID)
	if err != nil || saved.Revision != 2 || len(saved.Plugins) != 1 || saved.Plugins[0].Name != "probe" {
		t.Fatalf("stale confirmation changed recreated source: %+v %v", saved, err)
	}
	type importResult struct {
		source plugins.LibrarySource
		err    error
	}
	start, results := make(chan struct{}), make(chan importResult, 2)
	for _, url := range []string{"https://github.com/example/race", "https://github.com/EXAMPLE/RACE.git"} {
		go func(url string) {
			<-start
			source, err := service.AddSource(ctx, "codex", url)
			results <- importResult{source, err}
		}(url)
	}
	close(start)
	identities, revisions := map[string]bool{}, map[int64]bool{}
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatalf("concurrent rediscovery: %v", result.err)
		}
		identities[result.source.ID], revisions[result.source.Revision] = true, true
	}
	if len(identities) != 1 || !revisions[1] || !revisions[2] {
		t.Fatalf("concurrent rediscovery lost identity or revision: %v %v", identities, revisions)
	}
	items, err = service.Sources(ctx, "codex")
	if err != nil || len(items) != 2 {
		t.Fatalf("concurrent rediscovery created duplicate sources: %+v %v", items, err)
	}
	if calls != 1 {
		t.Fatal("library deletion called worker")
	}
}
