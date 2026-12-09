//go:build linux

package runhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/assembly/mcp"
)

func TestMCPProjectionRejectsTamperingAndStdio(t *testing.T) {
	root := t.TempDir()
	descriptor := filepath.Join(root, "mcp-digest")
	const id = "mcp-012345678901234567890123"
	projection := mcp.Snapshot{Agents: map[string][]mcp.Source{
		"omp":   {{ID: id, Transport: "stdio", Enabled: true}},
		"codex": {{ID: id, Transport: "http", Enabled: true}},
	}}
	data, err := json.Marshal(projection)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(data)
	digest := hex.EncodeToString(hash[:])
	path := filepath.Join(root, digest+".json")
	for _, file := range []struct{ path, data string }{{descriptor, digest}, {path, string(data)}} {
		if err := os.WriteFile(file.path, []byte(file.data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, failure := projectedMCPSource(root, descriptor, id); failure != wire.UnsupportedTransport {
		t.Fatalf("stdio or another agent's config accepted: %q", failure)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, failure := projectedMCPSource(root, descriptor, id); failure != wire.MCPSourceUnavailable {
		t.Fatalf("tampered snapshot accepted: %q", failure)
	}
}

func TestMCPHTTPFiltersCredentialsAndNeverFollowsCallRedirect(t *testing.T) {
	const token = "fixture-header-token"
	var leaked, calls, pings, deletes atomic.Int32
	pong := make(chan string, 1)
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer destination.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes.Add(1)
			if r.Header.Get("Mcp-Session-Id") != "fixture-session" || r.Header.Get("MCP-Protocol-Version") != mcpProtocol || r.Header.Get("Authorization") != "Bearer "+token {
				t.Error("cleanup did not target the authorized negotiated session")
			}
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var request struct {
			ID json.RawMessage
			Method string
			Params struct {
				Name string
				Arguments json.RawMessage
			}
		}
		var raw json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil || json.Unmarshal(raw, &request) != nil || r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("missing authorized MCP request")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if request.Method != "initialize" && (r.Header.Get("Mcp-Session-Id") != "fixture-session" || r.Header.Get("MCP-Protocol-Version") != mcpProtocol) {
			t.Error("missing negotiated MCP session")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var result string
		switch request.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "fixture-session")
			result = `{"protocolVersion":"2025-03-26","capabilities":{"tools":{}}}`
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			result = `{"tools":[{"name":"query"},{"name":"redirect"}]}`
		case "":
			var reply struct {
				JSONRPC string
				ID json.RawMessage
				Result json.RawMessage
			}
			if r.Method != http.MethodPost || json.Unmarshal(raw, &reply) != nil || reply.JSONRPC != "2.0" || string(reply.Result) != "{}" {
				t.Error("invalid ping response")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			pings.Add(1)
			pong <- string(reply.ID)
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/call":
			calls.Add(1)
			if request.Params.Name == "redirect" {
				http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
				return
			}
			if string(request.Params.Arguments) != `{"item":"safe"}` {
				t.Error("wrong explicit arguments")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for _, id := range []string{string(request.ID), `"probe"`} {
				fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%s,\"method\":\"ping\"}\n\n", id)
				w.(http.Flusher).Flush()
				select {
				case got := <-pong:
					if got != id {
						t.Errorf("pong ID = %s, want %s", got, id)
					}
				case <-r.Context().Done():
					return
				}
			}
			fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"item safe; %s; fixture-session\"}]}}\n\n", request.ID, token)
			return
		default:
			t.Error("unexpected MCP method")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, request.ID, result)
	}))
	defer source.Close()
	client, err := openMCP(t.Context(), mcp.Source{URL: source.URL, Headers: map[string]string{"Authorization": "Bearer " + token}})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.findTool(t.Context(), "query"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	text, failure := client.callTool(ctx, "query", json.RawMessage(`{"item":"safe"}`))
	if failure != "" || text != "item safe; [redacted]; [redacted]" || pings.Load() != 2 || calls.Load() != 1 {
		t.Fatalf("lost or unfiltered tool result, or wrong request counts: failure=%q pings=%d calls=%d", failure, pings.Load(), calls.Load())
	}
	text, failure = client.callTool(t.Context(), "redirect", json.RawMessage(`{}`))
	if text != "" || failure != wire.MCPResultUnknown || calls.Load() != 2 || leaked.Load() != 0 {
		t.Fatalf("redirect followed or retried: failure=%q calls=%d leaked=%d result=%t", failure, calls.Load(), leaked.Load(), strings.TrimSpace(text) != "")
	}
	client.close(t.Context())
	if deletes.Load() != 1 {
		t.Fatalf("want exactly one DELETE, got %d", deletes.Load())
	}
}

func TestMCPHTTPDeletesSessionOnInitializationFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var deletes atomic.Int32
	deleteCanceled := make(chan bool, 1)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodDelete:
			deletes.Add(1)
			if r.Header.Get("Mcp-Session-Id") != "fixture-session" || r.Header.Get("MCP-Protocol-Version") != mcpProtocol || r.Header.Get("Authorization") != "Bearer fixture" {
				t.Error("cleanup did not target the authorized negotiated session")
			}
			select {
			case <-r.Context().Done():
				deleteCanceled <- true
			case <-time.After(3 * time.Second):
				deleteCanceled <- false
			}
		case http.MethodPost:
			if r.Header.Get("Mcp-Session-Id") != "" {
				cancel()
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Mcp-Session-Id", "fixture-session")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","capabilities":{"tools":{}}}}`)
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	}))
	defer source.Close()
	client, err := openMCP(ctx, mcp.Source{URL: source.URL, Headers: map[string]string{"Authorization": "Bearer fixture"}})
	if client != nil || err != errMCPProtocol || deletes.Load() != 1 {
		t.Fatalf("wanted initialization failure and one DELETE; err=%v deletes=%d", err, deletes.Load())
	}
	if !<-deleteCanceled {
		t.Fatal("cleanup did not time out against an unresponsive server")
	}
}
