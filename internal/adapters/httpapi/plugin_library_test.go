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
	catalog := `{"name":"native","owner":{"name":"owner"},"plugins":[{"name":"probe","source":"./probe"},{"name":"second","source":"./second"}]}`
	service.ConfigureLibrary(fixtureStore(server), func(context.Context, string, string) ([]skills.File, skills.Source, error) {
		return []skills.File{{Path: ".omp-plugin/marketplace.json", Data: []byte(catalog)}}, skills.Source{Commit: strings.Repeat("a", 40)}, nil
	})
	server.SetPluginService(service)
	if r := doReq(t, server.Handler(), "GET", "/v1/plugin-sources?agent=omp", ""); r.Code != 401 {
		t.Fatalf("unauthenticated library read: %d", r.Code)
	}
	r := doBodyReq(t, server.Handler(), "POST", "/v1/plugin-sources", token, `{"agent":"omp","url":"https://github.com/example/catalog.git"}`)
	var source plugins.LibrarySource
	if r.Code != 201 || json.Unmarshal(r.Body.Bytes(), &source) != nil || len(source.Plugins) != 2 || source.URL != "https://github.com/example/catalog" {
		t.Fatalf("create without worker: %d %s", r.Code, r.Body.String())
	}
	if r := doReq(t, server.Handler(), "GET", "/v1/plugin-sources?agent=omp", token); r.Code != 200 || !strings.Contains(r.Body.String(), "probe@native") {
		t.Fatalf("saved discovery missing: %d %s", r.Code, r.Body.String())
	}
	if r := doReq(t, server.Handler(), "DELETE", "/v1/plugin-sources/"+source.ID+"/plugins/probe?revision=1", token); r.Code != 204 {
		t.Fatalf("entry deletion without worker: %d %s", r.Code, r.Body.String())
	}
	var listed struct {
		Items []plugins.LibrarySource `json:"items"`
	}
	r = doReq(t, server.Handler(), "GET", "/v1/plugin-sources?agent=omp", token)
	if json.Unmarshal(r.Body.Bytes(), &listed) != nil || len(listed.Items) != 1 || listed.Items[0].Revision != 2 || len(listed.Items[0].Plugins) != 1 || listed.Items[0].Plugins[0].Name != "second" {
		t.Fatalf("entry deletion affected its sibling: %d %s", r.Code, r.Body.String())
	}
	r = doBodyReq(t, server.Handler(), "POST", "/v1/plugin-sources", token, `{"agent":"omp","url":"https://github.com/EXAMPLE/CATALOG"}`)
	var refreshed plugins.LibrarySource
	if r.Code != 201 || json.Unmarshal(r.Body.Bytes(), &refreshed) != nil || refreshed.ID != source.ID || refreshed.Revision != 3 || len(refreshed.Plugins) != 2 {
		t.Fatalf("rediscovery did not restore deleted entry: %d %s", r.Code, r.Body.String())
	}
	if r := doReq(t, server.Handler(), "DELETE", "/v1/plugin-sources/"+source.ID+"/plugins/probe?revision=2", token); r.Code != 409 {
		t.Fatalf("stale entry confirmation accepted after rediscovery: %d %s", r.Code, r.Body.String())
	}
	if r := doReq(t, server.Handler(), "DELETE", "/v1/plugin-sources/"+source.ID+"/plugins/probe?revision=3", token); r.Code != 204 {
		t.Fatalf("restored entry deletion: %d %s", r.Code, r.Body.String())
	}
	if r := doReq(t, server.Handler(), "DELETE", "/v1/plugin-sources/"+source.ID+"/plugins/second?revision=4", token); r.Code != 204 {
		t.Fatalf("last entry deletion: %d %s", r.Code, r.Body.String())
	}
	r = doReq(t, server.Handler(), "GET", "/v1/plugin-sources?agent=omp", token)
	if json.Unmarshal(r.Body.Bytes(), &listed) != nil || len(listed.Items) != 0 {
		t.Fatalf("empty source remained after final entry deletion: %d %s", r.Code, r.Body.String())
	}
	r = doBodyReq(t, server.Handler(), "POST", "/v1/plugin-sources", token, `{"agent":"omp","url":"https://github.com/example/catalog"}`)
	var recreated plugins.LibrarySource
	if r.Code != 201 || json.Unmarshal(r.Body.Bytes(), &recreated) != nil || recreated.ID == source.ID || len(recreated.Plugins) != 2 {
		t.Fatalf("reimport after deletion failed: %d %s", r.Code, r.Body.String())
	}
	catalog = `{"name":"native","owner":{"name":"owner"},"plugins":[]}`
	r = doBodyReq(t, server.Handler(), "POST", "/v1/plugin-sources", token, `{"agent":"omp","url":"https://github.com/example/catalog"}`)
	if r.Code != 400 {
		t.Fatalf("empty discovery replaced a usable catalog: %d %s", r.Code, r.Body.String())
	}
	r = doReq(t, server.Handler(), "GET", "/v1/plugin-sources?agent=omp", token)
	if json.Unmarshal(r.Body.Bytes(), &listed) != nil || len(listed.Items) != 1 || listed.Items[0].Revision != recreated.Revision || len(listed.Items[0].Plugins) != 2 {
		t.Fatalf("failed discovery changed saved entries: %d %s", r.Code, r.Body.String())
	}
	for _, action := range []string{"source-add", "source-remove", "install"} {
		r := doBodyReq(t, server.Handler(), "POST", "/v1/containers/absent/plugins/codex", token, `{"action":"`+action+`","target":"probe@native","confirmed":true}`)
		if r.Code < 400 || r.Code >= 500 {
			t.Fatalf("retired %s accepted or reached worker: %d %s", action, r.Code, r.Body.String())
		}
	}
}
