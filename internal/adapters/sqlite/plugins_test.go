package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/assembly/plugins"
	"github.com/lorelum/agent-platform/internal/assembly/skills"
)

type pluginLibraryEnvironment struct{ locked bool }

func (e *pluginLibraryEnvironment) WaitLock(context.Context, string) (func(), error) {
	e.locked = true
	return func() { e.locked = false }, nil
}
func (*pluginLibraryEnvironment) MCPFacts(context.Context, string) (mcp.Facts, error) {
	return mcp.Facts{Running: true, Agents: map[string]bool{"codex": true}}, nil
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
	store, err := Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	service := plugins.New(nil, nil)
	fetch := func(context.Context, string, string) ([]skills.File, skills.Source, error) {
		return []skills.File{{Path: ".agents/plugins/marketplace.json", Data: []byte(`{"name":"native","plugins":[{"name":"probe","source":{"source":"local","path":"./plugins/probe"},"policy":{"installation":"AVAILABLE","authentication":"ON_INSTALL"}}]}`)}}, skills.Source{Commit: strings.Repeat("a", 40)}, nil
	}
	service.ConfigureLibrary(store, fetch)
	source, err := service.AddSource(ctx, "codex", "https://github.com/example/catalog.git")
	if err != nil {
		t.Fatal(err)
	}
	if source.URL != "https://github.com/example/catalog" || len(source.Plugins) != 1 {
		t.Fatalf("wrong catalog: %+v", source)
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
	if err != nil || len(items) != 1 || items[0].Commit != source.Commit || len(items[0].Plugins) != 1 || items[0].Plugins[0].ID != "probe@native" {
		t.Fatalf("catalog lost on reopen: %+v %v", items, err)
	}
	if _, err = service.Install(ctx, "worker", "omp", source.ID, "probe", true); err == nil || calls != 0 {
		t.Fatal("cross-agent entry dispatched")
	}
	if _, err = service.Install(ctx, "worker", "codex", source.ID, "probe", true); err != nil || calls != 1 {
		t.Fatalf("explicit application did not reach worker: %v", err)
	}
	if err = service.RemoveEntry(ctx, source.ID, "probe", 1); err != nil {
		t.Fatal(err)
	}
	if err = service.RemoveSource(ctx, source.ID, 1); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("stale deletion: %v", err)
	}
	if err = service.RemoveSource(ctx, source.ID, 2); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("library deletion called worker")
	}
}
