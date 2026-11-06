package httpapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/assembly/plugins"
	"github.com/lorelum/agent-platform/internal/assembly/skills"
)

func TestPluginLibraryHTTPWithoutWorker(t *testing.T) {
	const token = "plugin-library-test"
	server := newTestServer(t, token)
	service := plugins.New(nil, nil)
	service.ConfigureLibrary(fixtureStore(server), func(context.Context, string, string) ([]skills.File, skills.Source, error) {
		return []skills.File{{Path: ".omp-plugin/marketplace.json", Data: []byte(`{"name":"native","owner":{"name":"owner"},"plugins":[{"name":"probe","source":"./probe"}]}`)}}, skills.Source{Commit: strings.Repeat("a", 40)}, nil
	})
	server.SetPluginService(service)
	if r := doReq(t, server.Handler(), "GET", "/v1/plugin-sources?agent=omp", ""); r.Code != 401 {
		t.Fatalf("unauthenticated library read: %d", r.Code)
	}
	r := doBodyReq(t, server.Handler(), "POST", "/v1/plugin-sources", token, `{"agent":"omp","url":"https://github.com/example/catalog"}`)
	var source plugins.LibrarySource
	if r.Code != 201 || json.Unmarshal(r.Body.Bytes(), &source) != nil || len(source.Plugins) != 1 {
		t.Fatalf("create without worker: %d %s", r.Code, r.Body.String())
	}
	if r := doReq(t, server.Handler(), "GET", "/v1/plugin-sources?agent=omp", token); r.Code != 200 || !strings.Contains(r.Body.String(), "probe@native") {
		t.Fatalf("saved discovery missing: %d %s", r.Code, r.Body.String())
	}
	if r := doReq(t, server.Handler(), "DELETE", "/v1/plugin-sources/"+source.ID+"/plugins/probe?revision=1", token); r.Code != 204 {
		t.Fatalf("entry deletion without worker: %d %s", r.Code, r.Body.String())
	}
	if r := doReq(t, server.Handler(), "DELETE", "/v1/plugin-sources/"+source.ID+"?revision=2", token); r.Code != 204 {
		t.Fatalf("source deletion without worker: %d %s", r.Code, r.Body.String())
	}
	for _, action := range []string{"source-add", "source-remove", "install"} {
		r := doBodyReq(t, server.Handler(), "POST", "/v1/containers/absent/plugins/codex", token, `{"action":"`+action+`","target":"probe@native","confirmed":true}`)
		if r.Code < 400 || r.Code >= 500 {
			t.Fatalf("retired %s accepted or reached worker: %d %s", action, r.Code, r.Body.String())
		}
	}
}
