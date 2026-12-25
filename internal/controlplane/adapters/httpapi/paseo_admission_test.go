package httpapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	k8s "github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
)

func TestPaseoAdmissionRejectsLegacyCentral(t *testing.T) {
	uri, err := url.Parse(paseoCentralIdentity)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{URIs: []*url.URL{uri}}
	// The listener verifies the certificate chain before handing the request to HTTP.
	state := &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
	handler := NewPaseoAdmissionHandler(nil)
	r := httptest.NewRequest(http.MethodPost, "/internal/paseo/v1/remote-admit", strings.NewReader(`{"mode":"online","host":"ctr-0123456789ab.example.test","password":"fixture"}`))
	r.TLS = state
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	var refusal struct{ Code string }
	if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil {
		t.Fatalf("decode admission refusal: %v", err)
	}
	if w.Code != http.StatusBadRequest || refusal.Code != "incompatible_admission_protocol" {
		t.Fatalf("legacy admission returned HTTP %d (%q)", w.Code, refusal.Code)
	}
}

func TestPaseoWorkerStateStreamPublishesRelease(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server, store := newCreatorTestServer(t, &httpFakeOperator{}, &httpFakeRegistrar{})
	owner := createSessionFixtureUser(t, server, ctx, "conversation-stream-owner")
	worker := &environment.Container{ID: "ctr-0123456789ab", Name: "stream-worker", Framework: "omp", CustomEnabled: true, Status: "running", OwnerUserID: owner.ID}
	if err := createHTTPFixtureContainer(store, ctx, worker); err != nil {
		t.Fatal(err)
	}
	admission, err := usecase.NewPaseoAdmission(ctx, server.lifecycle, store, &k8s.Client{}, "example.test", "agents")
	if err != nil {
		t.Fatal(err)
	}
	runs := agentrun.New(store, unavailableRunTarget{}, slog.New(slog.DiscardHandler))
	admission.SetAgentConversations(runs)
	uri, err := url.Parse(paseoCentralIdentity)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{URIs: []*url.URL{uri}}
	handler := NewPaseoAdmissionHandler(admission)
	stream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
		handler.ServeHTTP(w, r)
	}))
	defer stream.Close()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, stream.URL+"/internal/paseo/v1/worker-states", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := stream.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	decoder := json.NewDecoder(response.Body)
	assertState := func(want string) usecase.PaseoWorkerSnapshot {
		t.Helper()
		var snapshot usecase.PaseoWorkerSnapshot
		if err := decoder.Decode(&snapshot); err != nil || snapshot.Workers[worker.ID].State != want {
			t.Fatalf("Worker states = %v, want %s: %v", snapshot, want, err)
		}
		return snapshot
	}
	running := assertState("unknown")
	if _, err := store.CreateProfile(ctx, owner.ID, "summary", "", agentrun.ProfileContent{
		Name: "Summary", Model: "offline/smoke", SystemInstructions: "Summarize",
	}); err != nil {
		t.Fatal(err)
	}
	assignHTTPTestProfile(t, store, owner.ID, worker.ID, "summary")
	if _, err := runs.Submit(ctx, owner.ID, agentrun.Submission{
		WorkerID: worker.ID, DefinitionID: "summary", Input: "work record", RequestKey: "background",
	}); err != nil {
		t.Fatal(err)
	}
	discovery := assertState("unknown")
	initial, changed := running.Workers[worker.ID], discovery.Workers[worker.ID]
	if discovery.Version.Sequence <= running.Version.Sequence || changed.AgentConversationsRevision == 0 ||
		initial.AgentConversationsRevision != 0 || changed.Revision != initial.Revision || changed.PodUID != initial.PodUID {
		t.Fatalf("conversation discovery retired the Worker or omitted its new revision: %+v -> %+v", running, discovery)
	}
	if err := server.lifecycle.Release(ctx, worker.ID); err != nil {
		t.Fatal(err)
	}
	released := assertState("released")
	if running.Version.Epoch == 0 || released.Version.Epoch != running.Version.Epoch ||
		released.Version.Sequence <= discovery.Version.Sequence ||
		released.Workers[worker.ID].Revision <= running.Workers[worker.ID].Revision {
		t.Fatalf("release did not advance the observation: running=%v released=%v", running, released)
	}
	restarted, err := usecase.NewPaseoAdmission(ctx, server.lifecycle, store, &k8s.Client{}, "example.test", "agents")
	if err != nil {
		t.Fatal(err)
	}
	restarted.SetAgentConversations(runs)
	afterRestart, err := restarted.WorkerStates(ctx)
	if err != nil || afterRestart.Version.Epoch <= released.Version.Epoch ||
		afterRestart.Workers[worker.ID] != released.Workers[worker.ID] {
		t.Fatalf("restart observations = %v, err=%v, before restart=%v", afterRestart, err, released)
	}
}

func TestPaseoAgentConversationRoutesScopeToCurrentWorker(t *testing.T) {
	ctx := context.Background()
	server, store := newCreatorTestServer(t, &httpFakeOperator{}, &httpFakeRegistrar{})
	owner := createSessionFixtureUser(t, server, ctx, "conversation-route-owner")
	const a = "ctr-000000000001"
	const b = "ctr-000000000002"
	const c = "ctr-000000000003"
	const otherWorker = "ctr-000000000004"
	const refs = `{"complete":true,"service":"worker","combination":{"agents":{"omp":{"repository":"fixture"}}}}`
	for _, id := range []string{a, b, c} {
		if err := store.RegisterEnvironment(ctx, &environment.Container{
			ID: id, Name: id, Framework: "omp", CustomEnabled: id != c, Status: "running", OwnerUserID: owner.ID, K8sRefsJSON: refs,
		}); err != nil {
			t.Fatal(err)
		}
	}
	otherOwner := createSessionFixtureUser(t, server, ctx, "conversation-route-other")
	if err := store.RegisterEnvironment(ctx, &environment.Container{
		ID: otherWorker, Name: otherWorker, Framework: "omp", CustomEnabled: true, Status: "running", OwnerUserID: otherOwner.ID, K8sRefsJSON: refs,
	}); err != nil {
		t.Fatal(err)
	}
	pods := &fixtureConversationPods{uids: map[string]string{a: "pod-a", b: "pod-b", c: "pod-c", otherWorker: "pod-other"}}
	admission, err := usecase.NewPaseoAdmission(ctx, server.lifecycle, store, pods, "example.test", "agents")
	if err != nil {
		t.Fatal(err)
	}
	runs := agentrun.New(store, pods, slog.New(slog.DiscardHandler))
	admission.SetAgentConversations(runs)
	if _, err := store.CreateProfile(ctx, owner.ID, "summary", "", agentrun.ProfileContent{
		Name: "Summary", Model: "offline/smoke", SystemInstructions: "Summarize",
	}); err != nil {
		t.Fatal(err)
	}
	assignHTTPTestProfile(t, store, owner.ID, a, "summary")
	const fixtureSkill = "sample-skill"
	const fixtureMCPSource = "mcp-111111111111111111111111"
	const writer = "writer"
	seedHTTPFixtureProfile(t, server.cfg.DBPath, owner.ID, writer, 1, "Writer", "offline/smoke", "Write results.", "", agentrun.ProfileCapabilities{
		Tools:        []string{wire.ResultTool},
		ToolPolicies: map[string]string{wire.ResultTool: "allow"},
		Skills:       map[string]string{fixtureSkill: ""},
	})
	for _, worker := range []string{a, b} {
		assignHTTPTestProfile(t, store, owner.ID, worker, writer)
	}
	lookup := wire.MCPToolRef{SourceID: fixtureMCPSource, ToolName: "lookup", Policy: "allow"}
	ask := wire.MCPToolRef{SourceID: fixtureMCPSource, ToolName: "search", Policy: "ask"}
	askOverride, allowOverride := lookup, ask
	askOverride.Policy, allowOverride.Policy = "ask", "allow"
	personal := agentrun.Profile{
		ProfileSummary: agentrun.ProfileSummary{ID: "on-call", Name: "On call", Model: "offline/smoke", ThinkingLevel: "low", Revision: 1},
		SystemInstructions: "Summarize incidents.",
		ProfileCapabilities: agentrun.ProfileCapabilities{NativeTools: []string{"read"}, MCPTools: []wire.MCPToolRef{askOverride, allowOverride}},
	}
	seedHTTPFixtureProfile(t, server.cfg.DBPath, owner.ID, personal.ID, personal.Revision, personal.Name, personal.Model, personal.SystemInstructions, string(personal.ThinkingLevel), personal.ProfileCapabilities)
	assignHTTPTestProfile(t, store, owner.ID, b, personal.ID)
	otherContent := agentrun.ProfileContent{
		Name: "Other on call", Model: "offline/smoke", ThinkingLevel: "high", SystemInstructions: "Summarize incidents.",
	}
	otherProfile, err := store.CreateProfile(ctx, otherOwner.ID, personal.ID, "", otherContent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishProfile(ctx, otherOwner.ID, otherProfile.ID, otherProfile.Revision, otherContent); err != nil {
		t.Fatal(err)
	}
	assignHTTPTestProfile(t, store, otherOwner.ID, otherWorker, otherProfile.ID)
	uri, err := url.Parse(paseoCentralIdentity)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{URIs: []*url.URL{uri}}
	handler := NewPaseoAdmissionHandler(admission)
	call := func(method, id, pod, suffix, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "/internal/paseo/v1/workers/"+id+"/agent-conversations"+suffix, strings.NewReader(body))
		if pod != "" {
			r.Header.Set("X-AP-Pod-UID", pod)
			r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s = %d (%s), want %d", method, suffix, w.Code, w.Body, want)
		}
		return w
	}
	call(http.MethodGet, a, "", "/definitions", "", http.StatusForbidden)
	call(http.MethodGet, a, "pod-b", "/definitions", "", http.StatusConflict)
	lookupCommand := "mcp:" + lookup.SourceID + ":" + lookup.ToolName
	askCommand := "mcp:" + ask.SourceID + ":" + ask.ToolName
	wantThinking := map[string]json.RawMessage{b: json.RawMessage(`"low"`), otherWorker: json.RawMessage(`"high"`)}
	assertDefinitions := func(id, pod string, want ...string) {
		t.Helper()
		res := call(http.MethodGet, id, pod, "/definitions", "", http.StatusOK)
		var result struct {
			Definitions []struct {
				agentrun.DefinitionSummary
				ConfiguredLevel json.RawMessage `json:"thinkingLevel"`
			}
		}
		if err := json.Unmarshal(res.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, def := range result.Definitions {
			ids = append(ids, def.DefinitionID)
			var wantLevel json.RawMessage
			if def.DefinitionID == personal.ID {
				wantLevel = wantThinking[id]
			}
			if string(def.ConfiguredLevel) != string(wantLevel) {
				t.Fatalf("%s definition %s thinkingLevel = %q, want %q", id, def.DefinitionID, def.ConfiguredLevel, wantLevel)
			}
			if def.DefinitionID == writer {
				hasCommand := func(name string) bool {
					return slices.ContainsFunc(def.Commands, func(cmd agentrun.Command) bool { return cmd.Name == name })
				}
				if !hasCommand("skill:"+fixtureSkill) || !hasCommand("tool:save_result") ||
					hasCommand("mcp:"+fixtureMCPSource+":lookup") {
					t.Fatalf("managed command discovery without native assembly: %+v", def.Commands)
				}
			}
			if def.DefinitionID == personal.ID {
				has := func(name string) bool {
					return slices.ContainsFunc(def.Commands, func(c agentrun.Command) bool { return c.Name == name })
				}
				if has(askCommand) != (id == b && pods.customMCP && slices.Contains(pods.publishedMCP, ask)) || has(lookupCommand) != (id == b && pods.customMCP) {
					t.Fatalf("menu must reflect current publication of allow and local config for ask: %+v", def.Commands)
				}
			}
		}
		if !slices.Equal(ids, want) {
			t.Fatalf("%s definitions = %v, want %v", id, ids, want)
		}
	}
	pods.commandsV2 = true
	pods.skillDirs = true
	assertDefinitions(a, "pod-a") // Managed v2 profiles require matching Worker runtime version.
	const managed = `{"definitionId":"on-call","messageId":"managed","input":"summarize","workspaceId":"work"}`
	call(http.MethodPost, b, "pod-b", "", managed, http.StatusNotFound)
	pods.runtimeVersion = customruntime.Version
	assertDefinitions(a, "pod-a", "summary", writer)
	pods.configuredMCP = []wire.MCPToolRef{lookup}
	pods.customMCP = true
	assertDefinitions(b, "pod-b", writer)
	call(http.MethodPost, b, "pod-b", "", managed, http.StatusNotFound)
	pods.thinkingLevel = true
	assertDefinitions(b, "pod-b", writer)
	overridden := call(http.MethodPost, b, "pod-b", "", managed, http.StatusConflict)
	if strings.TrimSpace(overridden.Body.String()) != `{"code":"worker_tool_policy_overrides_unavailable"}` {
		t.Fatalf("MCP policy override error = %s", overridden.Body)
	}
	pods.policyOverrides = true
	askOnly := agentrun.Profile{
		ProfileSummary: agentrun.ProfileSummary{ID: "ask-only", Name: "Ask only", Model: "offline/smoke", Revision: 1},
		SystemInstructions: "Check the inventory.",
		ProfileCapabilities: agentrun.ProfileCapabilities{MCPTools: []wire.MCPToolRef{askOverride}},
	}
	seedHTTPFixtureProfile(t, server.cfg.DBPath, owner.ID, askOnly.ID, askOnly.Revision, askOnly.Name, askOnly.Model, askOnly.SystemInstructions, "", askOnly.ProfileCapabilities)
	assignHTTPTestProfile(t, store, owner.ID, b, askOnly.ID)
	options := call(http.MethodGet, b, "pod-b", "/definitions?includeCommands=false", "", http.StatusOK)
	if strings.Contains(options.Body.String(), `"commands"`) || !strings.Contains(options.Body.String(), `"on-call"`) || len(pods.discoveries) != 0 {
		t.Fatalf("model options fetched or exposed commands: %s", options.Body)
	}
	filtered := call(http.MethodGet, b, "pod-b", "/definitions?definitionId="+writer, "", http.StatusOK)
	if strings.Contains(filtered.Body.String(), `"on-call"`) || len(pods.discoveries) != 0 {
		t.Fatalf("other definition fetched unrelated MCP selections: %s", filtered.Body)
	}
	askMenu := call(http.MethodGet, b, "pod-b", "/definitions?definitionId="+askOnly.ID, "", http.StatusOK)
	if !strings.Contains(askMenu.Body.String(), lookupCommand) || strings.Contains(askMenu.Body.String(), askCommand) || len(pods.discoveries) != 0 {
		t.Fatalf("ask menu must use local config alone: %s", askMenu.Body)
	}
	pods.publishedMCP = []wire.MCPToolRef{ask}
	aMenu := call(http.MethodGet, b, "pod-b", "/definitions?definitionId="+personal.ID, "", http.StatusOK)
	if !strings.Contains(aMenu.Body.String(), askCommand) || strings.Contains(aMenu.Body.String(), askOnly.ID) {
		t.Fatalf("selected model's menu did not use the filtered publication: %s", aMenu.Body)
	}
	if err := store.SetProfileAssignment(ctx, owner.ID, b, askOnly.ID, false); err != nil {
		t.Fatal(err)
	}
	pods.publishedMCP = []wire.MCPToolRef{lookup}
	assertDefinitions(b, "pod-b", personal.ID, writer)
	assertDefinitions(a, "pod-a", "summary", writer)
	assertDefinitions(otherWorker, "pod-other", personal.ID)
	assertDefinitions(c, "pod-c")
	call(http.MethodPost, c, "pod-c", "", managed, http.StatusNotFound)
	if len(pods.discoveries) != 2 || !slices.Equal(pods.discoveries[0], []wire.MCPToolRef{allowOverride}) ||
		!slices.Equal(pods.discoveries[1], []wire.MCPToolRef{allowOverride}) {
		t.Fatalf("only selected allow should be probed once per compatible menu: %+v", pods.discoveries)
	}
	pods.customMCP = false
	assertDefinitions(b, "pod-b", personal.ID, writer)
	command := `{"definitionId":"on-call","messageId":"unavailable-mcp","input":"/` + lookupCommand + `","workspaceId":"work"}`
	call(http.MethodPost, b, "pod-b", "/command-turns", command, http.StatusAccepted)
	accepted := call(http.MethodPost, b, "pod-b", "", managed, http.StatusAccepted)
	if len(pods.discoveries) != 2 {
		t.Fatal("ordinary admission performed MCP discovery")
	}
	var receiptWithThinking agentrun.Receipt
	if err := json.Unmarshal(accepted.Body.Bytes(), &receiptWithThinking); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordAgentRun(ctx, agentrun.Job{Run: agentrun.Run{Receipt: receiptWithThinking, Status: agentrun.Accepted}}, agentrun.Failed, "", "fixture_prebind_failure"); err != nil {
		t.Fatal(err)
	}
	pods.thinkingLevel = false
	call(http.MethodPost, b, "pod-b", "/"+receiptWithThinking.ConversationID+"/runs", `{"messageId":"new","input":"continue"}`, http.StatusConflict)
	if replay := call(http.MethodPost, b, "pod-b", "", managed, http.StatusAccepted); replay.Body.String() != accepted.Body.String() {
		t.Fatalf("lost receipt after thinking capability changed: %s", replay.Body)
	}
	updatedContent := agentrun.ProfileContent{
		Name: personal.Name, Model: personal.Model, ThinkingLevel: "auto", SystemInstructions: personal.SystemInstructions,
		ProfileCapabilities: agentrun.ProfileCapabilities{NativeTools: []string{"read"}, MCPTools: []wire.MCPToolRef{}},
	}
	updated, err := store.PublishProfile(ctx, owner.ID, personal.ID, personal.Revision, updatedContent)
	if err != nil {
		t.Fatal(err)
	}
	pods.thinkingLevel = true
	wantThinking[b] = json.RawMessage(`"auto"`)
	assertDefinitions(b, "pod-b", personal.ID, writer)
	assertDefinitions(otherWorker, "pod-other", personal.ID)
	updatedContent.ThinkingLevel = ""
	if _, err := store.PublishProfile(ctx, owner.ID, personal.ID, updated.Revision, updatedContent); err != nil {
		t.Fatal(err)
	}
	pods.thinkingLevel = false
	delete(wantThinking, b)
	assertDefinitions(b, "pod-b", personal.ID, writer)
	if err := store.SetProfileAssignment(ctx, owner.ID, b, personal.ID, false); err != nil {
		t.Fatal(err)
	}
	assertDefinitions(b, "pod-b", writer)
	for worker, want := range map[string]bool{a: true, b: true, c: false} {
		if offer, err := store.PaseoConversationHost(ctx, owner.ID, worker); err != nil || offer != want {
			t.Fatalf("Paseo provider eligibility for %s = %t, want %t: %v", worker, offer, want, err)
		}
	}
	pods.runtimeVersion = ""
	if replay := call(http.MethodPost, b, "pod-b", "", managed, http.StatusAccepted); replay.Body.String() != accepted.Body.String() {
		t.Fatalf("managed receipt changed after version loss: %s -> %s", accepted.Body, replay.Body)
	}
	pods.runtimeVersion = customruntime.Version
	pods.commandsV2 = false
	start := call(http.MethodPost, a, "pod-a", "", `{"definitionId":"summary","input":"read @literal","messageId":"draft","workspaceId":"original-workspace"}`, http.StatusAccepted)
	var receipt agentrun.Receipt
	if err := json.Unmarshal(start.Body.Bytes(), &receipt); err != nil {
		t.Fatal(err)
	}
	path := "/" + receipt.ConversationID
	call(http.MethodGet, b, "pod-b", path, "", http.StatusNotFound)
	call(http.MethodPost, b, "pod-b", path+"/runs/"+receipt.RunID+"/cancel", `{"messageId":"stop"}`, http.StatusNotFound)
	call(http.MethodGet, a, "pod-a", path+"/events?after=1000", "", http.StatusConflict)
	w := call(http.MethodGet, a, "pod-a", path, "", http.StatusOK)
	var snap agentrun.Snapshot
	if err := json.Unmarshal(w.Body.Bytes(), &snap); err != nil || snap.ActiveRunID != receipt.RunID || snap.Cursor != snap.SnapshotCursor {
		t.Fatalf("unexpected manual snapshot %+v, %v", snap, err)
	}
	seedHTTPFixtureProfile(t, server.cfg.DBPath, owner.ID, "summary", 2, "Summary", "offline/smoke", "Summarize", "", agentrun.ProfileCapabilities{
		MCPTools: []wire.MCPToolRef{lookup},
	})
	firstCommand := `{"definitionId":"summary","input":"/` + lookupCommand + `","messageId":"command-draft","workspaceId":"original-workspace"}`
	followCommand := `{"messageId":"command-next","input":"/` + lookupCommand + `"}`
	for _, turn := range []struct{ commandPath, legacyPath, body string }{
		{"/command-turns", "", firstCommand},
		{path + "/command-turns", path + "/runs", followCommand},
	} {
		call(http.MethodPost, a, "pod-a", turn.legacyPath, turn.body, http.StatusBadRequest)
		call(http.MethodPost, a, "pod-a", turn.commandPath, strings.Replace(turn.body, "lookup", "lookup []", 1), http.StatusBadRequest)
		rejected := call(http.MethodPost, a, "pod-a", turn.commandPath, turn.body, http.StatusConflict)
		if got := strings.TrimSpace(rejected.Body.String()); got != `{"code":"worker_run_commands_unavailable"}` {
			t.Fatalf("old Worker error = %s", got)
		}
	}
	call(http.MethodPost, b, "pod-b", path+"/command-turns", followCommand, http.StatusNotFound)
	// A failed attempt before binding leaves no Worker history to resume.
	job := agentrun.Job{Run: agentrun.Run{Receipt: receipt, Status: agentrun.Accepted}}
	if err := store.RecordAgentRun(ctx, job, agentrun.Failed, "", "fixture_prebind_failure"); err != nil {
		t.Fatal(err)
	}
	for _, turn := range []struct{ path, body string }{
		{"/command-turns", firstCommand},
		{path + "/command-turns", followCommand},
	} {
		pods.commandsV2 = true
		accepted := call(http.MethodPost, a, "pod-a", turn.path, turn.body, http.StatusAccepted)
		pods.commandsV2 = false
		replay := call(http.MethodPost, a, "pod-a", turn.path, turn.body, http.StatusAccepted)
		if replay.Body.String() != accepted.Body.String() {
			t.Fatalf("receipt changed across capability loss: %s -> %s", accepted.Body, replay.Body)
		}
		mismatch := call(http.MethodPost, a, "pod-a", turn.path, strings.Replace(turn.body, "lookup", "other", 1), http.StatusConflict)
		if got := strings.TrimSpace(mismatch.Body.String()); got != `{"code":"conflict"}` {
			t.Fatalf("mismatched replay error = %s", got)
		}
	}
	assignHTTPTestProfile(t, store, owner.ID, b, personal.ID)
	pods.thinkingLevel = true
	native := `{"definitionId":"on-call","input":"/tool:read {\"path\":\"README.md\"}","messageId":"native","workspaceId":"original-workspace"}`
	call(http.MethodPost, b, "pod-b", "", native, http.StatusBadRequest)
	pods.commandsV2 = true
	pods.runtimeVersion = "incompatible-runtime"
	call(http.MethodPost, b, "pod-b", "/command-turns", native, http.StatusConflict)
	pods.runtimeVersion = customruntime.Version
	call(http.MethodPost, b, "pod-b", "/command-turns", strings.Replace(native, "/tool:read", "/tool:bash", 1), http.StatusConflict)
	nativeAccepted := call(http.MethodPost, b, "pod-b", "/command-turns", native, http.StatusAccepted)
	pods.runtimeVersion = "incompatible-runtime"
	if replay := call(http.MethodPost, b, "pod-b", "/command-turns", native, http.StatusAccepted); replay.Body.String() != nativeAccepted.Body.String() {
		t.Fatalf("native command replay changed after Worker downgrade: %s -> %s", nativeAccepted.Body, replay.Body)
	}
	pods.uids[a] = "replacement-pod"
	call(http.MethodGet, a, "pod-a", path+"/events?after=0", "", http.StatusConflict)
	delete(pods.uids, a)
	call(http.MethodGet, a, "replacement-pod", path, "", http.StatusForbidden)
}

func TestPaseoConversationDeltaQueryParam(t *testing.T) {
	ctx := t.Context()
	server, store := newCreatorTestServer(t, &httpFakeOperator{}, &httpFakeRegistrar{})
	owner := createSessionFixtureUser(t, server, ctx, "delta-http-owner")
	const workerID = "ctr-000000000099"
	const refs = `{"complete":true,"service":"worker","combination":{"agents":{"omp":{"repository":"fixture"}}}}`
	if err := store.RegisterEnvironment(ctx, &environment.Container{
		ID: workerID, Name: workerID, Framework: "omp", CustomEnabled: true, Status: "running", OwnerUserID: owner.ID, K8sRefsJSON: refs,
	}); err != nil {
		t.Fatal(err)
	}
	pods := &fixtureConversationPods{uids: map[string]string{workerID: "pod-99"}}
	admission, err := usecase.NewPaseoAdmission(ctx, server.lifecycle, store, pods, "example.test", "agents")
	if err != nil {
		t.Fatal(err)
	}
	runs := agentrun.New(store, pods, slog.New(slog.DiscardHandler))
	admission.SetAgentConversations(runs)
	if _, err := store.CreateProfile(ctx, owner.ID, "summary", "", agentrun.ProfileContent{
		Name: "Summary", Model: "offline/smoke", SystemInstructions: "Summarize",
	}); err != nil {
		t.Fatal(err)
	}
	assignHTTPTestProfile(t, store, owner.ID, workerID, "summary")
	receipt, err := runs.StartConversation(ctx, agentrun.Scope{Owner: owner.ID, WorkerID: workerID, PodUID: "pod-99",
		RunCapabilities: agentrun.RunCapabilities{CustomRuntimeVersion: customruntime.Version}}, "", agentrun.ConversationInput{
		DefinitionID: "summary", WorkspaceID: "ws-1", MessageID: "m1", Input: "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := store.PendingAgentRuns(ctx)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("pending = %+v, %v", jobs, err)
	}
	job := jobs[0]
	v, bound, err := store.BindAgentRun(ctx, job, "pod-99")
	if err != nil || !bound {
		t.Fatalf("bind: %v, %v", bound, err)
	}
	job.Status, job.Revision = agentrun.Dispatching, v.Revision
	t1, d2, d3 := "Hello", " world", ""
	inTok := int64(42)
	if committed, err := store.RecordRunObservation(ctx, job, agentrun.Running, "", "", []wire.Event{
		{Seq: 1, RunID: job.RunID, Type: "assistant", ID: "a1", Text: &t1},
		{Seq: 2, RunID: job.RunID, Type: "assistant", ID: "a1", TextDelta: &d2},
		{Seq: 3, RunID: job.RunID, Type: "assistant", ID: "a1", TextDelta: &d3, Usage: &wire.Usage{InputTokens: &inTok}},
	}); err != nil || !committed {
		t.Fatalf("RecordRunObservation: committed=%v err=%v", committed, err)
	}

	uri, err := url.Parse(paseoCentralIdentity)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{URIs: []*url.URL{uri}}
	handler := NewPaseoAdmissionHandler(admission)
	get := func(suffix string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/internal/paseo/v1/workers/"+workerID+"/agent-conversations/"+receipt.ConversationID+suffix, nil)
		r.Header.Set("X-AP-Pod-UID", "pod-99")
		r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("GET %s = %d (%s), want %d", suffix, w.Code, w.Body, want)
		}
		return w
	}

	// Malformed or duplicate delta query values return 400.
	get("?delta=true", http.StatusBadRequest)
	get("?delta=1&delta=0", http.StatusBadRequest)
	get("/events?after=0&delta=bogus", http.StatusBadRequest)
	// Invalid cursor still returns 409 with delta=1.
	get("/events?after=999&delta=1", http.StatusConflict)

	// ?delta=1 returns compact textDelta events.
	wDelta := get("?delta=1", http.StatusOK)
	var snapDelta agentrun.Snapshot
	if err := json.Unmarshal(wDelta.Body.Bytes(), &snapDelta); err != nil {
		t.Fatal(err)
	}
	var deltaEvs []wire.Event
	for _, raw := range snapDelta.Events {
		var ev wire.Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Type == "assistant" {
			deltaEvs = append(deltaEvs, ev)
		}
	}
	if len(deltaEvs) != 3 ||
		deltaEvs[0].Text == nil || *deltaEvs[0].Text != "Hello" || deltaEvs[0].TextDelta != nil ||
		deltaEvs[1].Text != nil || deltaEvs[1].TextDelta == nil || *deltaEvs[1].TextDelta != " world" ||
		deltaEvs[2].Text != nil || deltaEvs[2].TextDelta == nil || *deltaEvs[2].TextDelta != "" || deltaEvs[2].Usage == nil {
		t.Fatalf("unexpected delta=1 assistant events: %+v", deltaEvs)
	}

	// Legacy snapshot (no delta param and delta=0) materializes full text.
	for _, suffix := range []string{"", "?delta=0"} {
		wLegacy := get(suffix, http.StatusOK)
		var snap agentrun.Snapshot
		if err := json.Unmarshal(wLegacy.Body.Bytes(), &snap); err != nil {
			t.Fatal(err)
		}
		var evs []wire.Event
		for _, raw := range snap.Events {
			var ev wire.Event
			if err := json.Unmarshal(raw, &ev); err != nil {
				t.Fatal(err)
			}
			if ev.Type == "assistant" {
				evs = append(evs, ev)
			}
		}
		if len(evs) != 3 ||
			evs[0].Text == nil || *evs[0].Text != "Hello" || evs[0].TextDelta != nil ||
			evs[1].Text == nil || *evs[1].Text != "Hello world" || evs[1].TextDelta != nil ||
			evs[2].Text == nil || *evs[2].Text != "Hello world" || evs[2].TextDelta != nil || evs[2].Usage == nil {
			t.Fatalf("unexpected legacy (%s) assistant events: %+v", suffix, evs)
		}
	}

	// Paginated after>0 legacy read reconstructs preceding text; delta=1 keeps delta.
	// Remaining events after assistant[0]: assistant[1], assistant[2] (usage-only), and run(running).
	firstAssistantSeq := deltaEvs[0].Seq
	wLegacyPage := get("/events?after="+strconv.FormatInt(firstAssistantSeq, 10), http.StatusOK)
	var legacyPage agentrun.EventPage
	if err := json.Unmarshal(wLegacyPage.Body.Bytes(), &legacyPage); err != nil {
		t.Fatal(err)
	}
	if len(legacyPage.Events) != 3 {
		t.Fatalf("legacy page len = %d, want 3", len(legacyPage.Events))
	}
	var pEv0, pEv1 wire.Event
	if err := json.Unmarshal(legacyPage.Events[0], &pEv0); err != nil || pEv0.Text == nil || *pEv0.Text != "Hello world" || pEv0.TextDelta != nil {
		t.Fatalf("legacy after>0 event[0] = %+v, err=%v", pEv0, err)
	}
	if err := json.Unmarshal(legacyPage.Events[1], &pEv1); err != nil || pEv1.Text == nil || *pEv1.Text != "Hello world" || pEv1.TextDelta != nil || pEv1.Usage == nil {
		t.Fatalf("legacy after>0 event[1] = %+v, err=%v", pEv1, err)
	}

	wDeltaPage := get("/events?after="+strconv.FormatInt(firstAssistantSeq, 10)+"&delta=1", http.StatusOK)
	var deltaPage agentrun.EventPage
	if err := json.Unmarshal(wDeltaPage.Body.Bytes(), &deltaPage); err != nil {
		t.Fatal(err)
	}
	if len(deltaPage.Events) != 3 {
		t.Fatalf("delta page len = %d, want 3", len(deltaPage.Events))
	}
	pEv0 = wire.Event{}
	if err := json.Unmarshal(deltaPage.Events[0], &pEv0); err != nil || pEv0.Text != nil || pEv0.TextDelta == nil || *pEv0.TextDelta != " world" {
		t.Fatalf("delta after>0 event[0] = %+v, err=%v", pEv0, err)
	}
	pEv1 = wire.Event{}
	if err := json.Unmarshal(deltaPage.Events[1], &pEv1); err != nil || pEv1.Text != nil || pEv1.TextDelta == nil || *pEv1.TextDelta != "" || pEv1.Usage == nil {
		t.Fatalf("delta after>0 event[1] = %+v, err=%v", pEv1, err)
	}
}

type interceptedEventsStore struct {
	*sqlite.Store
	mu          sync.Mutex
	onFinalRead func()
	sawInitial  bool
}

func (s *interceptedEventsStore) setOnFinalRead(fn func()) {
	s.mu.Lock()
	s.onFinalRead = fn
	s.sawInitial = false
	s.mu.Unlock()
}

func (s *interceptedEventsStore) ConversationEvents(ctx context.Context, scope agentrun.Scope, cid string, after int64, through *int64) (agentrun.EventPage, error) {
	s.mu.Lock()
	fn := s.onFinalRead
	if fn != nil {
		if !s.sawInitial {
			// Initial empty read inside WaitForEvents; let it proceed normally.
			s.sawInitial = true
			fn = nil
		} else {
			// Post-wait final read in the HTTP handler; fire once before entering SQLite.
			s.onFinalRead = nil
		}
	}
	s.mu.Unlock()
	if fn != nil {
		fn()
	}
	return s.Store.ConversationEvents(ctx, scope, cid, after, through)
}

func TestPaseoConversationEventsLongPollAndPostParkRevocation(t *testing.T) {
	ctx := t.Context()
	op := &httpFakeOperator{}
	server, store := newCreatorTestServer(t, op, &httpFakeRegistrar{})
	eventsStore := &interceptedEventsStore{Store: store}
	owner := createSessionFixtureUser(t, server, ctx, "longpoll-owner")
	const workerID = "ctr-000000000088"
	const refs = `{"complete":true,"service":"worker","combination":{"agents":{"omp":{"repository":"fixture"}}}}`
	registerWorker := func(id string) {
		t.Helper()
		if err := store.RegisterEnvironment(ctx, &environment.Container{
			ID: id, Name: id, Framework: "omp", CustomEnabled: true, Status: "running", OwnerUserID: owner.ID, K8sRefsJSON: refs,
		}); err != nil {
			t.Fatal(err)
		}
	}
	registerWorker(workerID)
	pods := &fixtureConversationPods{uids: map[string]string{workerID: "pod-88"}}
	admission, err := usecase.NewPaseoAdmission(ctx, server.lifecycle, store, pods, "example.test", "agents")
	if err != nil {
		t.Fatal(err)
	}
	runs := agentrun.New(eventsStore, pods, slog.New(slog.DiscardHandler))
	admission.SetAgentConversations(runs)
	if _, err := store.CreateProfile(ctx, owner.ID, "summary", "", agentrun.ProfileContent{
		Name: "Summary", Model: "offline/smoke", SystemInstructions: "Summarize",
	}); err != nil {
		t.Fatal(err)
	}
	assignHTTPTestProfile(t, store, owner.ID, workerID, "summary")
	receipt, err := runs.StartConversation(ctx, agentrun.Scope{Owner: owner.ID, WorkerID: workerID, PodUID: "pod-88",
		RunCapabilities: agentrun.RunCapabilities{CustomRuntimeVersion: customruntime.Version}}, "", agentrun.ConversationInput{
		DefinitionID: "summary", WorkspaceID: "ws-1", MessageID: "m1", Input: "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Mark first run terminal so follow-up runs can append events via StartConversation.
	jobs, err := store.PendingAgentRuns(ctx)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("pending = %+v, %v", jobs, err)
	}
	if err := store.RecordAgentRun(ctx, jobs[0], agentrun.Failed, "", "fixture_done"); err != nil {
		t.Fatal(err)
	}
	snap, err := runs.Snapshot(ctx, agentrun.Scope{Owner: owner.ID, WorkerID: workerID, PodUID: "pod-88"}, receipt.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	high := snap.SnapshotCursor

	uri, err := url.Parse(paseoCentralIdentity)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{URIs: []*url.URL{uri}}
	handler := NewPaseoAdmissionHandler(admission)
	doReq := func(reqCtx context.Context, method, wID, pod, cid, rawQuery string) *httptest.ResponseRecorder {
		path := "/internal/paseo/v1/workers/" + wID + "/agent-conversations/" + cid + "/events"
		if rawQuery != "" {
			path += "?" + rawQuery
		}
		r := httptest.NewRequest(method, path, nil).WithContext(reqCtx)
		r.Header.Set("X-AP-Pod-UID", pod)
		r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	// 1. Validation: invalid/negative/empty/duplicate/raw-parse-error waitMs -> 400 invalid_request.
	for _, q := range []string{
		"after=0&waitMs=-1",
		"after=0&waitMs=",
		"after=0&waitMs=abc",
		"after=0&waitMs=+10",
		"after=0&waitMs=100&waitMs=200",
		"after=0&waitMs=%ZZ",
		"after=0;waitMs=100",
	} {
		w := doReq(ctx, http.MethodGet, workerID, "pod-88", receipt.ConversationID, q)
		if w.Code != http.StatusBadRequest || strings.TrimSpace(w.Body.String()) != `{"code":"invalid_request"}` {
			t.Fatalf("query %q: status=%d body=%s, want 400 invalid_request", q, w.Code, w.Body.String())
		}
	}

	// 2. Invalid after with waitMs=4000 -> immediate 409; HEAD, through, unread events -> immediate 200.
	start := time.Now()
	if w := doReq(ctx, http.MethodGet, workerID, "pod-88", receipt.ConversationID, "after=999&waitMs=4000"); w.Code != http.StatusConflict || time.Since(start) >= 200*time.Millisecond {
		t.Fatalf("invalid after with waitMs: status=%d elapsed=%v", w.Code, time.Since(start))
	}
	start = time.Now()
	if w := doReq(ctx, http.MethodHead, workerID, "pod-88", receipt.ConversationID, "after="+strconv.FormatInt(high, 10)+"&waitMs=4000"); w.Code != http.StatusOK || time.Since(start) >= 200*time.Millisecond {
		t.Fatalf("HEAD with waitMs: status=%d elapsed=%v", w.Code, time.Since(start))
	}
	start = time.Now()
	if w := doReq(ctx, http.MethodGet, workerID, "pod-88", receipt.ConversationID, "after=0&through="+strconv.FormatInt(high, 10)+"&waitMs=4000"); w.Code != http.StatusOK || time.Since(start) >= 200*time.Millisecond {
		t.Fatalf("through backfill with waitMs: status=%d elapsed=%v", w.Code, time.Since(start))
	}
	start = time.Now()
	if w := doReq(ctx, http.MethodGet, workerID, "pod-88", receipt.ConversationID, "after=0&waitMs=4000"); w.Code != http.StatusOK || time.Since(start) >= 200*time.Millisecond {
		t.Fatalf("unread events with waitMs: status=%d elapsed=%v", w.Code, time.Since(start))
	}

	// 3. Budget headroom: remaining deadline < 2500ms returns immediate empty 200 page, never 500;
	// a small positive remaining budget (> 2500ms) parks briefly and still finishes inside the deadline.
	tightCtx, tightCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	start = time.Now()
	wTight := doReq(tightCtx, http.MethodGet, workerID, "pod-88", receipt.ConversationID, "after="+strconv.FormatInt(high, 10)+"&waitMs=4000")
	tightCancel()
	if wTight.Code != http.StatusOK || time.Since(start) >= 200*time.Millisecond {
		t.Fatalf("tight deadline budget: status=%d body=%s elapsed=%v", wTight.Code, wTight.Body.String(), time.Since(start))
	}
	shortCtx, shortCancel := context.WithTimeout(ctx, conversationWaitHeadroom+70*time.Millisecond)
	start = time.Now()
	wShort := doReq(shortCtx, http.MethodGet, workerID, "pod-88", receipt.ConversationID, "after="+strconv.FormatInt(high, 10)+"&waitMs=4000")
	shortElapsed := time.Since(start)
	shortCancel()
	if wShort.Code != http.StatusOK || shortElapsed < 40*time.Millisecond || shortElapsed >= time.Second {
		t.Fatalf("short positive budget: status=%d body=%s elapsed=%v", wShort.Code, wShort.Body.String(), shortElapsed)
	}

	type parkedResult struct {
		w  *httptest.ResponseRecorder
		at time.Time
	}
	// startParkedLongPoll launches an events long-poll and blocks until the initial
	// admission (including account, Worker, Secret, and Pod verification) has run.
	startParkedLongPoll := func(t *testing.T, reqCtx context.Context, wID, podUID, cid, query string) (<-chan parkedResult, int32) {
		t.Helper()
		before := pods.historyChecks.Load()
		ch := make(chan parkedResult, 1)
		go func() {
			w := doReq(reqCtx, http.MethodGet, wID, podUID, cid, query)
			ch <- parkedResult{w: w, at: time.Now()}
		}()
		for deadline := time.After(time.Second); pods.historyChecks.Load() == before; {
			select {
			case <-deadline:
				t.Fatal("long-poll request did not complete initial admission")
			case <-time.After(2 * time.Millisecond):
			}
		}
		// Allow WaitForEvents to complete its initial empty read and enter select.
		time.Sleep(15 * time.Millisecond)
		return ch, before
	}

	// 4. Fast wakeup (well below waitMs=4000 and old 750ms polling) when an event commits while parked, preserving delta=1.
	beforeHistPass := pods.historyPassChecks.Load()
	beforeAdmitPass := pods.admissionPassChecks.Load()
	resCh, _ := startParkedLongPoll(t, ctx, workerID, "pod-88", receipt.ConversationID, "after="+strconv.FormatInt(high, 10)+"&waitMs=4000&delta=1")
	followReceipt, err := runs.StartConversation(ctx, agentrun.Scope{Owner: owner.ID, WorkerID: workerID, PodUID: "pod-88",
		RunCapabilities: agentrun.RunCapabilities{CustomRuntimeVersion: customruntime.Version}}, receipt.ConversationID, agentrun.ConversationInput{
		MessageID: "m2", Input: "follow-up",
	})
	if err != nil {
		t.Fatal(err)
	}
	commitAt := time.Now()
	woken := <-resCh
	if woken.w.Code != http.StatusOK {
		t.Fatalf("woken status=%d body=%s", woken.w.Code, woken.w.Body.String())
	}
	if histDelta, admitDelta := pods.historyPassChecks.Load()-beforeHistPass, pods.admissionPassChecks.Load()-beforeAdmitPass; histDelta != 2 || admitDelta != 0 {
		t.Fatalf("parked long-poll credential routing: history=%d admission=%d, want 2 and 0", histDelta, admitDelta)
	}
	if latency := woken.at.Sub(commitAt); latency >= 500*time.Millisecond {
		t.Fatalf("HTTP long-poll wakeup too slow: %v", latency)
	}
	var wokenPage agentrun.EventPage
	if err := json.Unmarshal(woken.w.Body.Bytes(), &wokenPage); err != nil || len(wokenPage.Events) == 0 || wokenPage.Cursor <= high {
		t.Fatalf("woken page = %+v, err=%v", wokenPage, err)
	}
	high = wokenPage.Cursor
	// Complete m2 so subsequent tests can trigger commits cleanly.
	if err := store.RecordAgentRun(ctx, agentrun.Job{Run: agentrun.Run{Receipt: followReceipt, Status: agentrun.Accepted}}, agentrun.Failed, "", "done"); err != nil {
		t.Fatal(err)
	}
	snap, err = runs.Snapshot(ctx, agentrun.Scope{Owner: owner.ID, WorkerID: workerID, PodUID: "pod-88"}, receipt.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	high = snap.SnapshotCursor

	// 5. Client cancel while parked exits promptly without performing a post-wait admission re-check.
	cancelCtx, cancelReq := context.WithCancel(ctx)
	cancelCh, beforeChecks := startParkedLongPoll(t, cancelCtx, workerID, "pod-88", receipt.ConversationID, "after="+strconv.FormatInt(high, 10)+"&waitMs=4000")
	cancelReq()
	select {
	case <-cancelCh:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("canceled long-poll did not exit promptly")
	}
	if checks := pods.historyChecks.Load() - beforeChecks; checks != 1 {
		t.Fatalf("canceled long-poll ran %d history checks, want exactly 1 (initial admission only)", checks)
	}

	// 6. Post-park revocation: account disabled, secret revoked/replaced, pod replaced, release -> 403/409, NEVER 200.
	t.Run("post-park account disable returns 403", func(t *testing.T) {
		var hookFired bool
		var hookErr error
		eventsStore.setOnFinalRead(func() {
			hookFired = true
			u, err := store.GetAccount(ctx, owner.ID)
			if err != nil {
				hookErr = err
				return
			}
			origRev := u.Revision
			u.Enabled = false
			u.Revision++
			hookErr = store.UpdateAccount(ctx, u, origRev)
		})
		t.Cleanup(func() {
			eventsStore.setOnFinalRead(nil)
			u2, err := store.GetAccount(ctx, owner.ID)
			if err != nil {
				t.Fatalf("reload account for restore: %v", err)
			}
			if !u2.Enabled {
				rev := u2.Revision
				u2.Enabled = true
				u2.Revision++
				if err := store.UpdateAccount(ctx, u2, rev); err != nil {
					t.Fatalf("restore account enabled: %v", err)
				}
			}
		})
		w := doReq(ctx, http.MethodGet, workerID, "pod-88", receipt.ConversationID, "after="+strconv.FormatInt(high, 10)+"&waitMs=20")
		if !hookFired || hookErr != nil {
			t.Fatalf("post-wait disable hook failed: fired=%v err=%v", hookFired, hookErr)
		}
		if w.Code != http.StatusForbidden {
			t.Fatalf("after account disable: status=%d body=%s, want 403", w.Code, w.Body.String())
		}
	})

	t.Run("post-park secret revoke returns 403", func(t *testing.T) {
		var hookFired bool
		eventsStore.setOnFinalRead(func() {
			hookFired = true
			pods.setPodUID(workerID, "")
		})
		t.Cleanup(func() {
			eventsStore.setOnFinalRead(nil)
			pods.setPodUID(workerID, "pod-88")
		})
		w := doReq(ctx, http.MethodGet, workerID, "pod-88", receipt.ConversationID, "after="+strconv.FormatInt(high, 10)+"&waitMs=20")
		if !hookFired {
			t.Fatal("post-wait secret revoke hook did not fire")
		}
		if w.Code != http.StatusForbidden {
			t.Fatalf("after secret revoke: status=%d body=%s, want 403", w.Code, w.Body.String())
		}
	})

	t.Run("post-park password secret replacement S1 to S2 returns 403 and fresh S2 admission reads history", func(t *testing.T) {
		pods.setPasswordUID(workerID, "secret-uid-s1")
		t.Cleanup(func() { pods.setPasswordUID(workerID, "") })
		ch, before := startParkedLongPoll(t, ctx, workerID, "pod-88", receipt.ConversationID, "after="+strconv.FormatInt(high, 10)+"&waitMs=4000")
		// Replace only the Secret UID generation (S1 -> S2); Worker, Pod, account, and DB revisions stay unchanged.
		pods.setPasswordUID(workerID, "secret-uid-s2")
		secretRun, err := runs.StartConversation(ctx, agentrun.Scope{Owner: owner.ID, WorkerID: workerID, PodUID: "pod-88",
			RunCapabilities: agentrun.RunCapabilities{CustomRuntimeVersion: customruntime.Version}}, receipt.ConversationID, agentrun.ConversationInput{
			MessageID: "m-secret-rotate", Input: "after-secret-rotation",
		})
		if err != nil {
			t.Fatal(err)
		}
		res := <-ch
		if res.w.Code != http.StatusForbidden {
			t.Fatalf("after secret S1->S2 replacement: status=%d body=%s, want 403", res.w.Code, res.w.Body.String())
		}
		if checks := pods.historyChecks.Load() - before; checks != 2 {
			t.Fatalf("secret S1->S2 ran %d history checks, want 2 (initial S1 + post-wait S2 recheck)", checks)
		}
		// Fresh request admitted under S2 reads the newly committed event cleanly.
		freshResp := doReq(ctx, http.MethodGet, workerID, "pod-88", receipt.ConversationID, "after="+strconv.FormatInt(high, 10))
		if freshResp.Code != http.StatusOK {
			t.Fatalf("fresh S2 history read: status=%d body=%s, want 200", freshResp.Code, freshResp.Body.String())
		}
		var freshPage agentrun.EventPage
		if err := json.Unmarshal(freshResp.Body.Bytes(), &freshPage); err != nil || len(freshPage.Events) == 0 || freshPage.Cursor <= high {
			t.Fatalf("fresh S2 page = %+v, err=%v", freshPage, err)
		}
		if err := store.RecordAgentRun(ctx, agentrun.Job{Run: agentrun.Run{Receipt: secretRun, Status: agentrun.Accepted}}, agentrun.Failed, "", "done"); err != nil {
			t.Fatal(err)
		}
		snapAfterRotate, err := runs.Snapshot(ctx, agentrun.Scope{Owner: owner.ID, WorkerID: workerID, PodUID: "pod-88"}, receipt.ConversationID)
		if err != nil {
			t.Fatal(err)
		}
		high = snapAfterRotate.SnapshotCursor
	})

	t.Run("post-park pod replacement returns 409", func(t *testing.T) {
		before := pods.historyChecks.Load()
		var hookFired bool
		eventsStore.setOnFinalRead(func() {
			hookFired = true
			pods.setPodUID(workerID, "pod-88-replaced")
		})
		t.Cleanup(func() {
			eventsStore.setOnFinalRead(nil)
			pods.setPodUID(workerID, "pod-88")
		})
		w := doReq(ctx, http.MethodGet, workerID, "pod-88", receipt.ConversationID, "after="+strconv.FormatInt(high, 10)+"&waitMs=20")
		if !hookFired {
			t.Fatal("post-wait pod replacement hook did not fire")
		}
		if w.Code != http.StatusConflict {
			t.Fatalf("after pod replacement: status=%d body=%s, want 409", w.Code, w.Body.String())
		}
		if checks := pods.historyChecks.Load() - before; checks != 2 {
			t.Fatalf("pod replacement ran %d history checks, want 2", checks)
		}
	})

	t.Run("post-park worker release wakes immediately and returns 409", func(t *testing.T) {
		ch, _ := startParkedLongPoll(t, ctx, workerID, "pod-88", receipt.ConversationID, "after="+strconv.FormatInt(high, 10)+"&waitMs=4000")
		if err := server.lifecycle.Release(ctx, workerID); err != nil {
			t.Fatal(err)
		}
		relAt := time.Now()
		res := <-ch
		if res.w.Code != http.StatusConflict || res.at.Sub(relAt) >= 500*time.Millisecond {
			t.Fatalf("after worker release: status=%d body=%s elapsed=%v, want immediate 409", res.w.Code, res.w.Body.String(), res.at.Sub(relAt))
		}
	})

	t.Run("post-park accepted-only disable release wakes immediately and returns 409", func(t *testing.T) {
		const workerDisable = "ctr-000000000089"
		registerWorker(workerDisable)
		pods.setPodUID(workerDisable, "pod-89")
		assignHTTPTestProfile(t, store, owner.ID, workerDisable, "summary")
		recDisable, err := runs.StartConversation(ctx, agentrun.Scope{Owner: owner.ID, WorkerID: workerDisable, PodUID: "pod-89",
			RunCapabilities: agentrun.RunCapabilities{CustomRuntimeVersion: customruntime.Version}}, "", agentrun.ConversationInput{
			DefinitionID: "summary", WorkspaceID: "ws-1", MessageID: "m-disable", Input: "hello",
		})
		if err != nil {
			t.Fatal(err)
		}
		snapD, err := runs.Snapshot(ctx, agentrun.Scope{Owner: owner.ID, WorkerID: workerDisable, PodUID: "pod-89"}, recDisable.ConversationID)
		if err != nil {
			t.Fatal(err)
		}
		ch, _ := startParkedLongPoll(t, ctx, workerDisable, "pod-89", recDisable.ConversationID, "after="+strconv.FormatInt(snapD.SnapshotCursor, 10)+"&waitMs=4000")
		// Simulate accepted-only release where Scale 0 fails (no drain intent).
		op.mu.Lock()
		op.scaleErr = errors.New("scale unavailable")
		op.mu.Unlock()
		defer func() {
			op.mu.Lock()
			op.scaleErr = nil
			op.mu.Unlock()
		}()
		resDisable, _ := server.lifecycle.ReleaseForDisable(ctx, workerDisable)
		if !resDisable.Accepted {
			t.Fatalf("expected disable release accepted, got %+v", resDisable)
		}
		relAt := time.Now()
		res := <-ch
		if res.w.Code != http.StatusConflict || res.at.Sub(relAt) >= 500*time.Millisecond {
			t.Fatalf("after accepted-only disable release: status=%d body=%s elapsed=%v, want immediate 409", res.w.Code, res.w.Body.String(), res.at.Sub(relAt))
		}
	})

	t.Run("release committing cancelled event before final read returns 409 and never leaks cancelled event", func(t *testing.T) {
		const workerRace = "ctr-000000000090"
		registerWorker(workerRace)
		pods.setPodUID(workerRace, "pod-90")
		assignHTTPTestProfile(t, store, owner.ID, workerRace, "summary")
		recRace, err := runs.StartConversation(ctx, agentrun.Scope{Owner: owner.ID, WorkerID: workerRace, PodUID: "pod-90",
			RunCapabilities: agentrun.RunCapabilities{CustomRuntimeVersion: customruntime.Version}}, "", agentrun.ConversationInput{
			DefinitionID: "summary", WorkspaceID: "ws-1", MessageID: "m-race-release", Input: "hello",
		})
		if err != nil {
			t.Fatal(err)
		}
		snapRace, err := runs.Snapshot(ctx, agentrun.Scope{Owner: owner.ID, WorkerID: workerRace, PodUID: "pod-90"}, recRace.ConversationID)
		if err != nil {
			t.Fatal(err)
		}
		// Capture a valid pre-release history scope (with AuthGuard), then commit a
		// Worker release that atomically marks the Worker released AND appends an
		// accepted -> cancelled event into agent_conversation_events.
		_, preReleaseScope, err := admission.AgentConversations(ctx, workerRace, "pod-90", true)
		if err != nil {
			t.Fatal(err)
		}
		ch, _ := startParkedLongPoll(t, ctx, workerRace, "pod-90", recRace.ConversationID, "after="+strconv.FormatInt(snapRace.SnapshotCursor, 10)+"&waitMs=120")
		if err := server.lifecycle.Release(ctx, workerRace); err != nil {
			t.Fatal(err)
		}
		res := <-ch
		if res.w.Code != http.StatusConflict {
			t.Fatalf("post-release long-poll: status=%d body=%s, want 409", res.w.Code, res.w.Body.String())
		}
		// Even directly invoking the final Events read with the pre-release AuthGuard
		// after the release transaction committed MUST reject with ErrHistoryTargetChanged
		// rather than returning the newly appended cancelled event.
		if page, err := runs.Events(ctx, preReleaseScope, recRace.ConversationID, snapRace.SnapshotCursor, nil); !errors.Is(err, agentrun.ErrHistoryTargetChanged) {
			t.Fatalf("guarded Events after release = page:%+v err:%v, want ErrHistoryTargetChanged", page, err)
		}
		// Confirm the release transaction actually wrote a post-release event into SQLite.
		unguardedScope := agentrun.Scope{Owner: owner.ID, WorkerID: workerRace, PodUID: "pod-90"}
		if page, err := runs.Events(ctx, unguardedScope, recRace.ConversationID, snapRace.SnapshotCursor, nil); err != nil || len(page.Events) == 0 {
			t.Fatalf("expected release to append cancelled event, got page=%+v err=%v", page, err)
		}
	})

	t.Run("release during post-page external admission recheck discards materialized page and returns 409", func(t *testing.T) {
		const workerBarrier = "ctr-000000000091"
		registerWorker(workerBarrier)
		pods.setPodUID(workerBarrier, "pod-91")
		assignHTTPTestProfile(t, store, owner.ID, workerBarrier, "summary")
		recB, err := runs.StartConversation(ctx, agentrun.Scope{Owner: owner.ID, WorkerID: workerBarrier, PodUID: "pod-91",
			RunCapabilities: agentrun.RunCapabilities{CustomRuntimeVersion: customruntime.Version}}, "", agentrun.ConversationInput{
			DefinitionID: "summary", WorkspaceID: "ws-1", MessageID: "m-barrier-1", Input: "hello",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.RecordAgentRun(ctx, agentrun.Job{Run: agentrun.Run{Receipt: recB, Status: agentrun.Accepted}}, agentrun.Failed, "", "done"); err != nil {
			t.Fatal(err)
		}
		snapB, err := runs.Snapshot(ctx, agentrun.Scope{Owner: owner.ID, WorkerID: workerBarrier, PodUID: "pod-91"}, recB.ConversationID)
		if err != nil {
			t.Fatal(err)
		}

		recheckEntered := make(chan struct{})
		releaseRecheck := make(chan struct{})
		var calls atomic.Int32
		pods.setHistoryHook(func(id string) {
			if id == workerBarrier && calls.Add(1) == 2 {
				close(recheckEntered)
				<-releaseRecheck
			}
		})
		defer pods.setHistoryHook(nil)

		ch := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			ch <- doReq(ctx, http.MethodGet, workerBarrier, "pod-91", recB.ConversationID, "after="+strconv.FormatInt(snapB.SnapshotCursor, 10)+"&waitMs=4000")
		}()
		time.Sleep(25 * time.Millisecond)
		// Commit a real event so WaitForEvents wakes and s.Events materializes a non-empty page,
		// then pause inside the post-page admission recheck before releasing the Worker.
		if _, err := runs.StartConversation(ctx, agentrun.Scope{Owner: owner.ID, WorkerID: workerBarrier, PodUID: "pod-91",
			RunCapabilities: agentrun.RunCapabilities{CustomRuntimeVersion: customruntime.Version}}, recB.ConversationID, agentrun.ConversationInput{
			MessageID: "m-barrier-2", Input: "followup",
		}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-recheckEntered:
		case <-time.After(time.Second):
			t.Fatal("post-page admission recheck did not run")
		}
		if err := server.lifecycle.Release(ctx, workerBarrier); err != nil {
			t.Fatal(err)
		}
		close(releaseRecheck)

		w := <-ch
		if w.Code != http.StatusConflict {
			t.Fatalf("release during post-page recheck: status=%d body=%s, want 409", w.Code, w.Body.String())
		}
	})
}

type fixtureConversationPods struct {
	mu              sync.Mutex
	uids            map[string]string
	passwordUIDs    map[string]string
	commandsV2      bool
	runtimeVersion  string
	customMCP       bool
	skillDirs       bool
	thinkingLevel   bool
	policyOverrides bool
	configuredMCP   []wire.MCPToolRef
	publishedMCP    []wire.MCPToolRef
	discoveries     [][]wire.MCPToolRef
	historyChecks       atomic.Int32
	historyPassChecks   atomic.Int32
	admissionPassChecks atomic.Int32
	historyHook         func(workerID string)
}

func seedHTTPFixtureProfile(t *testing.T, dbPath, owner, id string, revision int64, name, model, instructions, thinking string, caps agentrun.ProfileCapabilities) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	def := agentrun.Definition{
		Model: model, ThinkingLevel: thinking, SystemInstructions: instructions,
		RuntimeVersion: customruntime.Version, NativeTools: caps.NativeTools, Tools: caps.Tools,
		ToolPolicies: caps.ToolPolicies, Skills: caps.Skills, MCPTools: caps.MCPTools,
	}
	if def.NativeTools == nil {
		def.NativeTools = []string{}
	}
	if def.Tools == nil {
		def.Tools = []string{}
	}
	if def.ToolPolicies == nil {
		def.ToolPolicies = map[string]string{}
	}
	if def.Skills == nil {
		def.Skills = map[string]string{}
	}
	if def.MCPTools == nil {
		def.MCPTools = []wire.MCPToolRef{}
	}
	vals := []any{owner, id, revision, name, model, instructions, def.ContentID(), def.RuntimeVersion, "", thinking}
	for _, field := range []any{def.NativeTools, def.Tools, def.ToolPolicies, def.Skills, def.MCPTools} {
		data, err := json.Marshal(field)
		if err != nil {
			t.Fatal(err)
		}
		vals = append(vals, string(data))
	}
	if _, err := db.Exec(`INSERT INTO agent_run_definitions(owner_user_id,definition_id,revision,profile_name,model,system_instructions,content_id,runtime_version,official_version,thinking_level,native_tools,tools,tool_policies,skills,mcp_tools)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, vals...); err != nil {
		t.Fatal(err)
	}
}

func (p *fixtureConversationPods) setPasswordUID(workerID, uid string) {
	p.mu.Lock()
	if uid == "" {
		delete(p.passwordUIDs, workerID)
	} else {
		if p.passwordUIDs == nil {
			p.passwordUIDs = make(map[string]string)
		}
		p.passwordUIDs[workerID] = uid
	}
	p.mu.Unlock()
}

func (p *fixtureConversationPods) setHistoryHook(fn func(workerID string)) {
	p.mu.Lock()
	p.historyHook = fn
	p.mu.Unlock()
}

func (p *fixtureConversationPods) setPodUID(workerID, uid string) {
	p.mu.Lock()
	if uid == "" {
		delete(p.uids, workerID)
	} else {
		p.uids[workerID] = uid
	}
	p.mu.Unlock()
}

func (p *fixtureConversationPods) Target(context.Context, agentrun.Job) (agentrun.Target, error) {
	return nil, agentrun.ErrUnavailable
}

func (p *fixtureConversationPods) ConversationCapabilities(_ context.Context, scope agentrun.Scope) (agentrun.RunCapabilities, error) {
	p.mu.Lock()
	uid := p.uids[scope.WorkerID]
	caps := agentrun.RunCapabilities{SaveResult: true, CommandsV2: p.commandsV2, CustomRuntimeVersion: p.runtimeVersion, CustomMCPConfigured: p.customMCP, SkillDirs: p.skillDirs, ThinkingLevel: p.thinkingLevel, PolicyOverrides: p.policyOverrides}
	p.mu.Unlock()
	if uid != scope.PodUID {
		return agentrun.RunCapabilities{}, agentrun.ErrPodReplaced
	}
	return caps, nil
}

func (p *fixtureConversationPods) AvailableManagedMCP(ctx context.Context, scope agentrun.Scope) ([]wire.MCPToolRef, error) {
	if _, err := p.ConversationCapabilities(ctx, scope); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.configuredMCP, nil
}

func (p *fixtureConversationPods) DiscoverManagedMCP(ctx context.Context, scope agentrun.Scope, refs []wire.MCPToolRef) ([]wire.MCPToolRef, error) {
	if _, err := p.ConversationCapabilities(ctx, scope); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.discoveries = append(p.discoveries, slices.Clone(refs))
	return p.publishedMCP, nil
}

func (p *fixtureConversationPods) ReadPaseoPasswordGeneration(_ context.Context, id string) (string, string, error) {
	p.admissionPassChecks.Add(1)
	return p.readPasswordGeneration(id)
}

func (p *fixtureConversationPods) ReadPaseoHistoryPasswordGeneration(_ context.Context, id string) (string, error) {
	p.historyPassChecks.Add(1)
	_, uid, err := p.readPasswordGeneration(id)
	return uid, err
}

func (p *fixtureConversationPods) readPasswordGeneration(id string) (string, string, error) {
	p.mu.Lock()
	uid := p.uids[id]
	passwordUID := p.passwordUIDs[id]
	p.mu.Unlock()
	if uid == "" {
		return "", "", environment.ErrObjectNotFound
	}
	if passwordUID != "" {
		return "", passwordUID, nil
	}
	return "", "fixture-password-generation", nil
}

func (p *fixtureConversationPods) ReadPaseoServerID(context.Context, string) (string, error) {
	return "", environment.ErrObjectNotFound
}

func (p *fixtureConversationPods) VerifyPaseoHistoryTarget(ctx context.Context, id string, _ environment.K8sRefs, pod string) error {
	p.historyChecks.Add(1)
	p.mu.Lock()
	hook := p.historyHook
	p.mu.Unlock()
	if hook != nil {
		hook(id)
	}
	_, err := p.ConversationCapabilities(ctx, agentrun.Scope{WorkerID: id, PodUID: pod})
	return err
}
