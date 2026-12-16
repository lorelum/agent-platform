//go:build linux

package runhost

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
)

func setTestWebConfig(t *testing.T, content string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := webSearchConfigFile
	webSearchConfigFile = path
	t.Cleanup(func() { webSearchConfigFile = prev })
}

func TestWebSearchAndFetchTavilyAndExa(t *testing.T) {
	var tavilyHits, exaHits atomic.Int32
	largeDoc := strings.Repeat("中文文档段落A", 65000) // > 1.2 MiB UTF-8, < 2 MiB
	tavily := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tavilyHits.Add(1)
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer tvly-secret-test" {
			t.Errorf("unexpected tavily auth/method: %s auth=%q", r.Method, r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/tavily/search":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode tavily search: %v", err)
			}
			if body["query"] != "worker access" || body["time_range"] != "week" || body["max_results"] != float64(1) || body["search_depth"] != "basic" {
				t.Errorf("unexpected tavily search body: %#v", body)
			}
			_, _ = w.Write([]byte(`{"results":[{"title":"bad","url":"javascript:alert(1)","content":"drop"},{"title":"userinfo","url":"https://user:pass@example.org","content":"drop"},{"title":"selected result","url":"https://example.org/one","content":"fixture snippet"},{"title":"other","url":"https://example.org/two","content":"ignored"}]}`))
		case "/tavily/extract":
			var body struct {
				URLs         []string `json:"urls"`
				ExtractDepth string   `json:"extract_depth"`
				Format       string   `json:"format"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode tavily extract: %v", err)
			}
			if len(body.URLs) != 1 || body.URLs[0] != "https://example.org/long" || body.ExtractDepth != "basic" || body.Format != "markdown" {
				t.Errorf("unexpected tavily extract body: %+v", body)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]string{{"url": "https://example.org/long", "raw_content": largeDoc}},
			})
		default:
			t.Errorf("unexpected tavily path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tavily.Close()

	exa := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exaHits.Add(1)
		if r.Method != http.MethodPost || r.Header.Get("x-api-key") != "exa-secret-test" {
			t.Errorf("unexpected exa auth/method: %s key=%q", r.Method, r.Header.Get("x-api-key"))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/exa/search":
			var body struct {
				Query              string `json:"query"`
				NumResults         int    `json:"numResults"`
				Type               string `json:"type"`
				StartPublishedDate string `json:"startPublishedDate"`
				Contents           struct {
					Highlights struct {
						MaxCharacters int `json:"maxCharacters"`
					} `json:"highlights"`
				} `json:"contents"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode exa search: %v", err)
			}
			parsed, err := time.Parse(time.RFC3339, body.StartPublishedDate)
			if body.Query != "exa query" || body.NumResults != 3 || body.Type != "auto" || body.Contents.Highlights.MaxCharacters != exaHighlightMaxChars || err != nil || time.Since(parsed) > 25*time.Hour {
				t.Errorf("unexpected exa search body: %+v err=%v", body, err)
			}
			_, _ = w.Write([]byte(`{"results":[{"title":"Exa Doc","url":"https://docs.example.org/a","highlights":["line1","line2"]}]}`))
		case "/exa/contents":
			var body struct {
				URLs []string `json:"urls"`
				Text struct {
					MaxCharacters int `json:"maxCharacters"`
				} `json:"text"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode exa contents: %v", err)
			}
			if len(body.URLs) != 1 || body.Text.MaxCharacters != 2000+exaFetchTruncationHeadroom {
				t.Errorf("unexpected exa contents body: %+v", body)
			}
			switch body.URLs[0] {
			case "https://docs.example.org/a":
				_, _ = w.Write([]byte(`{"results":[{"url":"https://docs.example.org/a","title":"Exa Title","text":"Clean extracted body"}]}`))
			case "https://docs.example.org/long":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"results": []map[string]string{{"url": "https://docs.example.org/long", "title": "Long Exa", "text": strings.Repeat("E", 2000+exaFetchTruncationHeadroom)}},
				})
			default:
				t.Errorf("unexpected exa contents url: %s", body.URLs[0])
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			t.Errorf("unexpected exa path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer exa.Close()

	h := &Host{}
	call := func(names []string, tool, args string) runnerToolReply {
		return h.executeNativeTool(t.Context(), wire.Manifest{NativeTools: names}, runnerFrame{ToolName: tool, CallID: "c1", Arguments: json.RawMessage(args)}, nil)
	}

	// Missing config fails closed without panicking or leaking internals.
	prev := webSearchConfigFile
	webSearchConfigFile = filepath.Join(t.TempDir(), "missing.json")
	if reply := call([]string{"web_search"}, "web_search", `{"query":"hello"}`); reply.Error != webSearchUnavailableError {
		t.Fatalf("missing config search = %+v", reply)
	}
	if reply := call([]string{"web_fetch"}, "web_fetch", `{"url":"https://example.org/doc"}`); reply.Error != webFetchUnavailableError {
		t.Fatalf("missing config fetch = %+v", reply)
	}
	webSearchConfigFile = prev

	// Non-loopback plaintext HTTP provider endpoint must be rejected.
	setTestWebConfig(t, `{"providers":[{"provider":"tavily","apiKey":"tvly-secret-test","endpoint":"http://api.tavily.com"}]}`)
	if reply := call([]string{"web_search"}, "web_search", `{"query":"hello"}`); reply.Error != webSearchUnavailableError {
		t.Fatalf("non-loopback http endpoint = %+v", reply)
	}

	// Configure Tavily and verify selection gating, input validation, OMP 19.6 unknown fields, and large fetch truncation.
	setTestWebConfig(t, `{"providers":[{"provider":"tavily","apiKey":"tvly-secret-test","endpoint":"`+tavily.URL+`/tavily"}]}`)
	if reply := call([]string{"read"}, "web_search", `{"query":"worker access"}`); reply.Error != "tool_not_selected" {
		t.Fatalf("unselected search = %+v", reply)
	}
	if reply := call([]string{"web_search"}, "web_fetch", `{"url":"https://example.org/long"}`); reply.Error != "tool_not_selected" {
		t.Fatalf("unselected fetch = %+v", reply)
	}
	for _, bad := range []string{`{"query":"   "}`, `{"query":"ok","recency":"decade"}`} {
		if reply := call([]string{"web_search"}, "web_search", bad); reply.Error != wire.RunCommandInvalid {
			t.Fatalf("bad search %s = %+v", bad, reply)
		}
	}
	for _, badURL := range []string{
		`file:///etc/passwd`,
		`https://user:pass@example.org/a`,
		`http://localhost:8080/a`,
		`http://127.0.0.1/a`,
		`http://10.0.0.1/a`,
		`http://[::ffff:127.0.0.1]/a`,
		`https://svc.local/a`,
	} {
		if reply := call([]string{"web_fetch"}, "web_fetch", `{"url":"`+badURL+`"}`); reply.Error != wire.RunCommandInvalid {
			t.Fatalf("bad fetch url %s = %+v", badURL, reply)
		}
	}
	if tavilyHits.Load() != 0 {
		t.Fatalf("denied/invalid requests reached tavily: %d", tavilyHits.Load())
	}

	// Unknown optional fields from newer OMP schemas must be tolerated.
	searchReply := call([]string{"web_search"}, "web_search", `{"query":"worker access","recency":"week","limit":8,"num_search_results":1,"provider":"auto","include_domains":["example.org"]}`)
	var searchOut struct {
		Result struct {
			Content []struct{ Text string }
			Details struct {
				Provider    string `json:"provider"`
				ResultCount int    `json:"resultCount"`
			}
		}
	}
	if searchReply.Error != "" || json.Unmarshal([]byte(searchReply.Result), &searchOut) != nil || len(searchOut.Result.Content) != 1 ||
		searchOut.Result.Content[0].Text != "1. selected result\nhttps://example.org/one\nfixture snippet\n" ||
		searchOut.Result.Details.Provider != "tavily" || searchOut.Result.Details.ResultCount != 1 {
		t.Fatalf("tavily search = %+v", searchReply)
	}

	fetchReply := call([]string{"web_fetch"}, "web_fetch", `{"url":"https://example.org/long","max_chars":1200,"extra_field":true}`)
	var fetchOut struct {
		Result struct {
			Content []struct{ Text string }
			Details struct {
				Provider  string `json:"provider"`
				URL       string `json:"url"`
				Truncated bool   `json:"truncated"`
			}
		}
	}
	if fetchReply.Error != "" || json.Unmarshal([]byte(fetchReply.Result), &fetchOut) != nil || len(fetchOut.Result.Content) != 1 ||
		fetchOut.Result.Details.Provider != "tavily" || fetchOut.Result.Details.URL != "https://example.org/long" || !fetchOut.Result.Details.Truncated ||
		!utf8.ValidString(fetchOut.Result.Content[0].Text) || !strings.HasSuffix(fetchOut.Result.Content[0].Text, "\n\n[Truncated]") {
		t.Fatalf("tavily fetch = %+v", fetchReply)
	}

	// Configure Exa and verify search + fetch.
	setTestWebConfig(t, `{"providers":[{"provider":"exa","apiKey":"exa-secret-test","endpoint":"`+exa.URL+`/exa"}]}`)
	exaSearch := call([]string{"web_search"}, "web_search", `{"query":"exa query","recency":"day","limit":3}`)
	if exaSearch.Error != "" || json.Unmarshal([]byte(exaSearch.Result), &searchOut) != nil ||
		searchOut.Result.Details.Provider != "exa" || searchOut.Result.Details.ResultCount != 1 ||
		!strings.Contains(searchOut.Result.Content[0].Text, "line1\nline2") {
		t.Fatalf("exa search = %+v", exaSearch)
	}
	exaFetch := call([]string{"web_fetch"}, "web_fetch", `{"url":"https://docs.example.org/a","max_chars":2000}`)
	if exaFetch.Error != "" || json.Unmarshal([]byte(exaFetch.Result), &fetchOut) != nil ||
		fetchOut.Result.Details.Provider != "exa" || fetchOut.Result.Details.Truncated ||
		!strings.Contains(fetchOut.Result.Content[0].Text, "# Exa Title\nURL: https://docs.example.org/a\n\nClean extracted body") {
		t.Fatalf("exa fetch = %+v", exaFetch)
	}
	exaLongFetch := call([]string{"web_fetch"}, "web_fetch", `{"url":"https://docs.example.org/long","max_chars":2000}`)
	if exaLongFetch.Error != "" || json.Unmarshal([]byte(exaLongFetch.Result), &fetchOut) != nil ||
		fetchOut.Result.Details.Provider != "exa" || !fetchOut.Result.Details.Truncated ||
		!strings.HasSuffix(fetchOut.Result.Content[0].Text, "\n\n[Truncated]") {
		t.Fatalf("exa long fetch = %+v", exaLongFetch)
	}
	if exaHits.Load() != 3 {
		t.Fatalf("exa hits = %d, want 3", exaHits.Load())
	}
}

func TestWebFallbackRedirectAndEmptyResults(t *testing.T) {
	var redirected, exaHits atomic.Int32
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Add(1)
	}))
	defer outside.Close()

	var tavilyMode atomic.Value
	tavilyMode.Store("429")
	tavily := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch tavilyMode.Load().(string) {
		case "429":
			w.WriteHeader(http.StatusTooManyRequests)
		case "empty":
			_, _ = w.Write([]byte(`{"results":[]}`))
		case "failed-extract":
			_, _ = w.Write([]byte(`{"results":[],"failed_results":[{"url":"https://example.org/doc","error":"blocked"}]}`))
		case "redirect":
			http.Redirect(w, r, outside.URL, http.StatusFound)
		}
	}))
	defer tavily.Close()

	exa := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exaHits.Add(1)
		switch r.URL.Path {
		case "/search":
			_, _ = w.Write([]byte(`{"results":[{"title":"Fallback Hit","url":"https://example.org/fb","highlights":["from exa"]}]}`))
		case "/contents":
			_, _ = w.Write([]byte(`{"results":[{"url":"https://example.org/doc","title":"Fallback Doc","text":"from exa fetch"}]}`))
		}
	}))
	defer exa.Close()

	setTestWebConfig(t, `{"providers":[{"provider":"tavily","apiKey":"tvly-key-never-leak","endpoint":"`+tavily.URL+`"},{"provider":"exa","apiKey":"exa-key-never-leak","endpoint":"`+exa.URL+`"}]}`)
	h := &Host{}
	call := func(tool, args string) runnerToolReply {
		return h.executeNativeTool(t.Context(), wire.Manifest{NativeTools: []string{"web_search", "web_fetch"}}, runnerFrame{ToolName: tool, CallID: "fb1", Arguments: json.RawMessage(args)}, nil)
	}

	// 429 on Tavily falls back to Exa.
	reply := call("web_search", `{"query":"fallback"}`)
	if reply.Error != "" || !strings.Contains(reply.Result, `"provider":"exa"`) || !strings.Contains(reply.Result, "from exa") {
		t.Fatalf("429 fallback = %+v", reply)
	}
	if exaHits.Load() != 1 {
		t.Fatalf("exaHits = %d, want 1", exaHits.Load())
	}

	// Valid empty 200 search results from Tavily must NOT fall back to Exa.
	tavilyMode.Store("empty")
	reply = call("web_search", `{"query":"nothing"}`)
	if reply.Error != "" || !strings.Contains(reply.Result, `"provider":"tavily"`) || !strings.Contains(reply.Result, "No search results.") || exaHits.Load() != 1 {
		t.Fatalf("empty search triggered fallback or failed: %+v exaHits=%d", reply, exaHits.Load())
	}

	// Failed extraction on Tavily falls back to Exa.
	tavilyMode.Store("failed-extract")
	reply = call("web_fetch", `{"url":"https://example.org/doc"}`)
	if reply.Error != "" || !strings.Contains(reply.Result, `"provider":"exa"`) || !strings.Contains(reply.Result, "from exa fetch") || exaHits.Load() != 2 {
		t.Fatalf("fetch fallback = %+v exaHits=%d", reply, exaHits.Load())
	}

	// Redirect from sole provider must be blocked without leaking credentials or hitting redirect target.
	setTestWebConfig(t, `{"providers":[{"provider":"tavily","apiKey":"tvly-key-never-leak","endpoint":"`+tavily.URL+`"}]}`)
	tavilyMode.Store("redirect")
	reply = call("web_search", `{"query":"redir"}`)
	if reply.Error != webSearchUnavailableError || redirected.Load() != 0 || strings.Contains(reply.Error+reply.Result, "tvly-key-never-leak") {
		t.Fatalf("redirect = %+v redirected=%d", reply, redirected.Load())
	}
}
