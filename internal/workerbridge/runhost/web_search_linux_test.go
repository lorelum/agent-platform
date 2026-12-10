//go:build linux

package runhost

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
)

func TestWebSearchUsesBoundSelectionAndConfiguredProvider(t *testing.T) {
	var hits, redirected atomic.Int32
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected.Add(1) }))
	defer outside.Close()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/engine/search" || r.Method != "GET" || r.URL.Query().Get("format") != "json" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected search request: %s %s", r.Method, r.URL.Path)
		}
		switch r.URL.Query().Get("q") {
		case "worker access":
			if r.URL.Query().Get("time_range") != "month" {
				t.Errorf("time_range = %q", r.URL.Query().Get("time_range"))
			}
			_, _ = w.Write([]byte(`{"results":[{"title":"selected result","url":"https://example.org/one","content":"fixture snippet"},{"title":"other","url":"https://example.org/two"}]}`))
		case "redirect":
			http.Redirect(w, r, outside.URL, http.StatusFound)
		default:
			t.Error("unexpected provider query")
		}
	}))
	defer provider.Close()
	t.Setenv("SEARXNG_ENDPOINT", provider.URL+"/engine")
	h := &Host{}
	call := func(names []string, args string) runnerToolReply {
		return h.executeNativeTool(t.Context(), "", wire.Manifest{NativeTools: names}, runnerFrame{ToolName: "web_search", CallID: "search1", Arguments: json.RawMessage(args)})
	}
	selected := []string{"web_search"}
	const args = `{"query":"worker access","recency":"week","limit":8,"num_search_results":1,"max_tokens":100,"temperature":0}`
	if reply := call([]string{"read"}, args); reply.Error != "tool_not_selected" {
		t.Fatal(reply)
	}
	if reply := call(selected, `{"query":"anything","endpoint":"https://example.org"}`); reply.Error != wire.RunCommandInvalid {
		t.Fatal(reply)
	}
	if hits.Load() != 0 {
		t.Fatal("denied request reached provider")
	}
	reply := call(selected, args)
	var result struct {
		Result struct {
			Content []struct{ Text string }
			Details struct {
				Provider    string
				ResultCount int
			}
		}
	}
	if reply.Error != "" || json.Unmarshal([]byte(reply.Result), &result) != nil || len(result.Result.Content) != 1 || result.Result.Content[0].Text != "1. selected result\nhttps://example.org/one\nfixture snippet\n" || result.Result.Details.Provider != "searxng" || result.Result.Details.ResultCount != 1 || hits.Load() != 1 {
		t.Fatalf("search = %+v, calls=%d", reply, hits.Load())
	}
	if reply := call(selected, `{"query":"redirect"}`); reply.Error != "web_search_provider_unavailable" || redirected.Load() != 0 {
		t.Fatalf("redirect=%+v remote=%d", reply, redirected.Load())
	}
}
