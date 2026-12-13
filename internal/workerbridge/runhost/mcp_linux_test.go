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
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
	"github.com/lorelum/agent-platform/internal/workercontract/mcpprojection"
)

func TestMCPProjectionRejectsTamperingAndStdio(t *testing.T) {
	root := t.TempDir()
	descriptor := filepath.Join(root, "mcp-digest")
	const id = "mcp-012345678901234567890123"
	projection := mcpprojection.Snapshot{Agents: map[string][]mcpprojection.Source{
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
	client, err := openMCP(t.Context(), mcpprojection.Source{URL: source.URL, Headers: map[string]string{"Authorization": "Bearer " + token}})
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
	client, err := openMCP(ctx, mcpprojection.Source{URL: source.URL, Headers: map[string]string{"Authorization": "Bearer fixture"}})
	if client != nil || err != errMCPProtocol || deletes.Load() != 1 {
		t.Fatalf("wanted initialization failure and one DELETE; err=%v deletes=%d", err, deletes.Load())
	}
	if !<-deleteCanceled {
		t.Fatal("cleanup did not time out against an unresponsive server")
	}
}

func TestManagedMCPProjectsAndDispatchesOnlySelectedAndApproved(t *testing.T) {
	const secondID = "mcp-000000000000000000000493"
	var calls, requests, secondRequests atomic.Int32
	type methodCounts struct{ initialize, list, call atomic.Int32 }
	var firstMethods, secondMethods methodCounts
	var revoked, slowSecond atomic.Bool
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		identity := strings.TrimPrefix(r.URL.Path, "/")
		if r.Header.Get("Authorization") != "Bearer fixture-"+identity {
			t.Error("MCP requests crossed source credentials")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if identity == "second" {
			secondRequests.Add(1)
			if slowSecond.Load() {
				select {
				case <-r.Context().Done():
				case <-time.After(time.Second):
				}
				return
			}
		}
		var request struct {
			ID json.RawMessage
			Method string
			Params struct{ Name string }
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		methods := &firstMethods
		if identity == "second" {
			methods = &secondMethods
		}
		w.Header().Set("Content-Type", "application/json")
		var result string
		switch request.Method {
		case "initialize":
			methods.initialize.Add(1)
			result = `{"protocolVersion":"2025-03-26","capabilities":{"tools":{}}}`
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			methods.list.Add(1)
			result = `{"tools":[{"name":"lookup","inputSchema":{"type":"object","properties":{"query":{"type":"string"}}}},{"name":"search","inputSchema":{"type":"object"}},{"name":"other","inputSchema":{"type":"object"}}]}`
			if revoked.Load() && identity == "second" {
				result = `{"tools":[]}`
			}
		case "tools/call":
			methods.call.Add(1)
			calls.Add(1)
			if request.Params.Name != "lookup" && request.Params.Name != "search" {
				t.Errorf("unexpected tool invoked: %s", request.Params.Name)
			}
			result = fmt.Sprintf(`{"content":[{"type":"text","text":%q}]}`, request.Params.Name+" result from "+identity)
		default:
			t.Errorf("unexpected MCP request: %s", request.Method)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, request.ID, result)
	}))
	defer source.Close()
	root := t.TempDir()
	sourceFile := filepath.Join(root, "source.json")
	config := fmt.Sprintf(`{"sources":{%q:{"url":%q,"headers":{"Authorization":"Bearer fixture-first"}},%q:{"url":%q,"headers":{"Authorization":"Bearer fixture-second"}}}}`,
		customruntime.MCPSourceID, source.URL+"/first", secondID, source.URL+"/second")
	if err := os.WriteFile(sourceFile, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	const runID = "11111111-1111-1111-1111-111111111111"
	dir := filepath.Join(root, runID)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	run := &activeRun{record: record{Observation: wire.Observation{RunID: runID}}}
	h := &Host{ctx: t.Context(), root: root, active: map[string]*activeRun{runID: run}}
	first := wire.MCPToolRef{SourceID: customruntime.MCPSourceID, ToolName: "lookup", Policy: "allow"}
	second := wire.MCPToolRef{SourceID: secondID, ToolName: "lookup", Policy: "allow"}
	ask := wire.MCPToolRef{SourceID: customruntime.MCPSourceID, ToolName: "search", Policy: "ask"}
	m := wire.Manifest{RuntimeVersion: customruntime.Version, Mode: wire.Interactive}
	unavailable := filepath.Join(root, "absent.json")
	invalid := filepath.Join(root, "invalid.json")
	if err := os.WriteFile(invalid, []byte(`{"sources":{"broken":`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []wire.MCPToolRef{first, ask} {
		m.MCPTools = []wire.MCPToolRef{ref}
		cmd := wire.RunCommand{Kind: "mcp", SourceID: ref.SourceID, Name: ref.ToolName}
		if tools, digests, failure := discoverManagedMCP(t.Context(), unavailable, m); failure != "" || len(tools) != 0 || len(digests) != 0 {
			t.Fatalf("ordinary %s discovery did not omit the absent source: %+v, %s", ref.Policy, tools, failure)
		}
		if _, failure := prepareMCP(m, cmd, unavailable); failure != wire.MCPSourceUnavailable {
			t.Fatalf("explicit %s command with absent source = %s", ref.Policy, failure)
		}
		if _, _, failure := discoverManagedMCP(t.Context(), invalid, m); failure != wire.MCPSourceInvalid {
			t.Fatalf("invalid configuration for %s was not surfaced: %s", ref.Policy, failure)
		}
		if _, failure := prepareMCP(m, cmd, invalid); failure != wire.MCPSourceInvalid {
			t.Fatalf("explicit %s command with invalid source = %s", ref.Policy, failure)
		}
	}
	if requests.Load() != 0 {
		t.Fatalf("absent or malformed MCP source caused %d requests", requests.Load())
	}
	m.MCPTools = nil
	if refs := configuredManagedMCP(sourceFile, []wire.MCPToolRef{first, second, ask}); len(refs) != 3 || requests.Load() != 0 {
		t.Fatalf("configured lookup contacted MCP or lost sources: %v", refs)
	}
	unregistered := second
	unregistered.ToolName = "not-registered"
	if refs := refreshedManagedMCP(t.Context(), sourceFile, []wire.MCPToolRef{first, second, ask}, []wire.MCPToolRef{ask, unregistered}); len(refs) != 1 || refs[0] != ask || requests.Load() != 0 {
		t.Fatalf("ask-only refresh contacted MCP or returned unregistered refs: %v", refs)
	}
	if tools, _, failure := discoverManagedMCP(t.Context(), sourceFile, m); len(tools) != 0 || failure != "" || requests.Load() != 0 {
		t.Fatal("unselected MCP caused an outbound request")
	}
	m.MCPTools = []wire.MCPToolRef{ask}
	tools, digests, failure := discoverManagedMCP(t.Context(), sourceFile, m)
	if failure != "" || len(tools) != 1 || tools[0].ToolName != "search" || requests.Load() != 0 {
		t.Fatalf("ask startup contacted MCP or lost the selected tool: %+v (%s)", tools, failure)
	}
	digest := digests[[2]string{ask.SourceID, ask.ToolName}]
	frame := runnerFrame{Frame: wire.Frame{Type: "mcp_call"}, SourceID: customruntime.MCPSourceID, ToolName: "search", CallID: "model-1", Arguments: json.RawMessage(`{}`)}
	for _, test := range []struct{ mode, toolName, failure string }{
		{wire.Unattended, "search", wire.MCPApprovalDenied},
		{wire.Interactive, "other", wire.MCPToolNotSelected},
	} {
		m.Mode, frame.ToolName = test.mode, test.toolName
		reply, unknown := h.executeRunnerTool(t.Context(), dir, run, m, frame, sourceFile, digest)
		if unknown || reply.Error != test.failure || calls.Load() != 0 {
			t.Fatalf("rejected %s: reply=%+v, calls=%d", test.toolName, reply, calls.Load())
		}
	}
	m.Mode, frame.ToolName = wire.Interactive, "search"
	for _, decision := range []string{"deny", "allow"} {
		frame.CallID = "search-" + decision
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		replyCh := make(chan runnerToolReply, 1)
		go func() {
			reply, _ := h.executeRunnerTool(ctx, dir, run, m, frame, sourceFile, digest)
			replyCh <- reply
		}()
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		approvalID := runnerApprovalID(modelMCPCallPrefix, frame.CallID)
		for {
			h.mu.Lock()
			ready := run.mcp != nil && run.mcp.CallID == approvalID
			if ready {
				if requests.Load() != 0 {
					t.Error("search contacted MCP before approval")
				}
				if got := h.mcpPermission(run.record, wire.Control{CallID: approvalID, Decision: decision}); got != http.StatusNoContent {
					t.Errorf("approval decision status: %d", got)
				}
			}
			h.mu.Unlock()
			if ready {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("approval was never requested")
			case <-tick.C:
			}
		}
		select {
		case reply := <-replyCh:
			if decision == "deny" && (reply.Error != wire.MCPApprovalDenied || requests.Load() != 0) {
				t.Fatalf("denied search contacted MCP: %+v, requests=%d", reply, requests.Load())
			}
			if decision == "allow" && (reply.Error != "" || reply.Result != "search result from first" || calls.Load() != 1) {
				t.Fatalf("approved search did not dispatch once: %+v, calls=%d", reply, calls.Load())
			}
		case <-ctx.Done():
			t.Fatal("approval was not resolved")
		}
	}
	slowSecond.Store(true)
	secondAsk := second
	secondAsk.Policy = "ask"
	registeredMenus := []wire.MCPToolRef{first, secondAsk}
	beforeInit, beforeList, beforeCalls := firstMethods.initialize.Load(), firstMethods.list.Load(), firstMethods.call.Load()
	refs := refreshedManagedMCP(t.Context(), sourceFile, registeredMenus, []wire.MCPToolRef{first})
	if len(refs) != 1 || refs[0] != first {
		t.Fatalf("A menu returned the wrong refs: %+v", refs)
	}
	refs = refreshedManagedMCP(t.Context(), sourceFile, registeredMenus, []wire.MCPToolRef{secondAsk})
	if len(refs) != 1 || refs[0] != secondAsk {
		t.Fatalf("B ask-only menu returned the wrong refs: %+v", refs)
	}
	aInit, aList, aCall := firstMethods.initialize.Load()-beforeInit, firstMethods.list.Load()-beforeList, firstMethods.call.Load()-beforeCalls
	bInit, bList, bCall := secondMethods.initialize.Load(), secondMethods.list.Load(), secondMethods.call.Load()
	if aInit != 1 || aList != 1 || aCall != 0 || bInit != 0 || bList != 0 || bCall != 0 || secondRequests.Load() != 0 {
		t.Fatalf("menu MCP initialize/list/call: A=%d/%d/%d B=%d/%d/%d (B total %d)", aInit, aList, aCall, bInit, bList, bCall, secondRequests.Load())
	}
	slowSecond.Store(false)
	beforeDiscovery := requests.Load()
	m.MCPTools = []wire.MCPToolRef{first, second}
	tools, digests, failure = discoverManagedMCP(t.Context(), sourceFile, m)
	if failure != "" || len(tools) != 2 || tools[0].Name == tools[1].Name || tools[0].SourceID != first.SourceID || tools[1].SourceID != second.SourceID ||
		!strings.Contains(string(tools[0].InputSchema), `"query":{"type":"string"}`) || requests.Load()-beforeDiscovery != 6 {
		t.Fatalf("managed schema projection: %+v (%s), requests=%d", tools, failure, requests.Load())
	}
	digest = digests[[2]string{first.SourceID, first.ToolName}]
	frame.ToolName, frame.CallID = "lookup", "model-2"
	reply, unknown := h.executeRunnerTool(t.Context(), dir, run, m, frame, sourceFile, digest)
	if unknown || reply.Error != "" || reply.Result != "lookup result from first" || calls.Load() != 2 {
		t.Fatalf("allowed lookup: %+v, calls=%d", reply, calls.Load())
	}
	command, err := wire.ParseRunCommand("/mcp:" + second.SourceID + ":lookup {}")
	if err != nil {
		t.Fatal(err)
	}
	invocation, failure := prepareMCP(m, command, sourceFile)
	if failure != "" {
		t.Fatal(failure)
	}
	text, _, failure := h.executeMCP(t.Context(), dir, run, mcpCallID(runID), command, invocation)
	if failure != "" || text != "lookup result from second" || calls.Load() != 3 {
		t.Fatalf("explicit lookup: text=%q failure=%s calls=%d", text, failure, calls.Load())
	}
	revoked.Store(true)
	frame.SourceID = second.SourceID
	reply, unknown = h.executeRunnerTool(t.Context(), dir, run, m, frame, sourceFile, digests[[2]string{second.SourceID, second.ToolName}])
	if unknown || reply.Error != wire.MCPToolUnavailable || calls.Load() != 3 {
		t.Fatalf("remote removal did not block dispatch: %+v, calls=%d", reply, calls.Load())
	}
	beforeRefresh := requests.Load()
	missing := first
	missing.ToolName = "missing"
	registered := []wire.MCPToolRef{first, second, ask, missing}
	available := refreshedManagedMCP(t.Context(), sourceFile, registered, registered)
	if len(available) != 2 || available[0] != first || available[1] != ask || requests.Load()-beforeRefresh != 6 || calls.Load() != 3 {
		t.Fatalf("refresh did not isolate missing tools or group on source: refs=%+v, requests=%d, calls=%d", available, requests.Load()-beforeRefresh, calls.Load())
	}
	tools, digests, failure = discoverManagedMCP(t.Context(), sourceFile, m)
	if failure != "" || len(tools) != 1 || tools[0].SourceID != first.SourceID || digests[[2]string{second.SourceID, second.ToolName}] != "" {
		t.Fatalf("startup did not omit removed tool: %+v (%s)", tools, failure)
	}
	m.MCPTools = append(m.MCPTools, missing)
	_, digests, failure = discoverManagedMCP(t.Context(), sourceFile, m)
	frame.SourceID, frame.ToolName = missing.SourceID, missing.ToolName
	beforeDispatch := requests.Load()
	reply, unknown = h.executeRunnerTool(t.Context(), dir, run, m, frame, sourceFile, digests[[2]string{frame.SourceID, frame.ToolName}])
	if failure != "" || unknown || reply.Error != wire.MCPToolUnavailable || requests.Load() != beforeDispatch {
		t.Fatalf("a sibling's schema made an unavailable tool dispatchable: %+v, requests=%d", reply, requests.Load()-beforeDispatch)
	}
	_, _, failure = h.executeMCP(t.Context(), dir, run, mcpCallID(runID), command, invocation)
	if failure != wire.MCPToolUnavailable || calls.Load() != 3 {
		t.Fatalf("explicit dispatch did not reject removed tool: %s, calls=%d", failure, calls.Load())
	}
	// Bind policies opposite to the inventory in both directions.
	registered = []wire.MCPToolRef{first, ask}
	upgraded := ask
	upgraded.Policy = "allow"
	downgraded := first
	downgraded.Policy = "deny"
	beforeRefresh = requests.Load()
	available = refreshedManagedMCP(t.Context(), sourceFile, registered, []wire.MCPToolRef{downgraded, upgraded})
	if len(available) != 2 || available[0] != downgraded || available[1] != upgraded || requests.Load()-beforeRefresh != 3 {
		t.Fatalf("refresh did not preserve binding policies: %+v; requests=%d", available, requests.Load()-beforeRefresh)
	}
	frame.SourceID, frame.ToolName = first.SourceID, first.ToolName
	command = wire.RunCommand{Kind: "mcp", SourceID: frame.SourceID, Name: frame.ToolName, Arguments: frame.Arguments}
	for _, tc := range []struct{ policy, mode, failure string }{
		{"deny", wire.Interactive, wire.MCPPolicyDenied},
		{"ask", wire.Unattended, wire.MCPApprovalDenied},
	} {
		selected := first
		selected.Policy = tc.policy
		m.MCPTools, m.Mode = []wire.MCPToolRef{selected}, tc.mode
		beforeDispatch = requests.Load()
		tools, _, failure = discoverManagedMCP(t.Context(), sourceFile, m)
		reply, unknown = h.executeRunnerTool(t.Context(), dir, run, m, frame, sourceFile, digest)
		_, explicitFailure := prepareMCP(m, command, sourceFile)
		if failure != "" || len(tools) != 0 || unknown || reply.Error != tc.failure || explicitFailure != tc.failure || requests.Load() != beforeDispatch {
			t.Fatalf("%s/%s ran MCP: bootstrap=%+v/%s model=%+v explicit=%s requests=%d",
				tc.policy, tc.mode, tools, failure, reply, explicitFailure, requests.Load()-beforeDispatch)
		}
	}
}
