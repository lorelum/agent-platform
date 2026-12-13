package httpapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	k8s "github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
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
	if _, err := runs.Publish(ctx, owner.ID, "summary", agentrun.Definition{
		Model: "offline/smoke", SystemInstructions: "Summarize", Tools: []string{},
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
	if _, err := runs.Publish(ctx, owner.ID, "summary", agentrun.Definition{
		Model: "offline/smoke", SystemInstructions: "Summarize", Tools: []string{},
	}); err != nil {
		t.Fatal(err)
	}
	assignHTTPTestProfile(t, store, owner.ID, a, "summary")
	daily := agentrun.DailyReportProfile().ID
	for _, worker := range []string{a, b} {
		assignHTTPTestProfile(t, store, owner.ID, worker, daily)
	}
	var lookup, ask wire.MCPToolRef
	for _, ref := range customruntime.Inventory().MCPTools {
		if ref.ToolName == customruntime.MCPToolName {
			lookup = ref
		} else if ref.Policy == "ask" {
			ask = ref
		}
	}
	askOverride, allowOverride := lookup, ask
	askOverride.Policy, allowOverride.Policy = "ask", "allow"
	personal, err := store.CreateProfile(ctx, owner.ID, "on-call", "", agentrun.ProfileContent{
		Name: "On call", Model: "offline/smoke", ThinkingLevel: "low", SystemInstructions: "Summarize incidents.",
		ProfileCapabilities: agentrun.ProfileCapabilities{NativeTools: []string{"read"}, MCPTools: []wire.MCPToolRef{askOverride, allowOverride}},
	})
	if err != nil {
		t.Fatal(err)
	}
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
			if def.DefinitionID == daily {
				hasCommand := func(name string) bool {
					return slices.ContainsFunc(def.Commands, func(cmd agentrun.Command) bool { return cmd.Name == name })
				}
				if !hasCommand("skill:"+customruntime.SkillName) || !hasCommand("tool:save_report") ||
					hasCommand("mcp:"+customruntime.MCPSourceID+":"+customruntime.MCPToolName) {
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
	assertDefinitions(a, "pod-a", "summary") // Legacy entries do not require the managed runner.
	const managed = `{"definitionId":"on-call","messageId":"managed","input":"summarize","workspaceId":"work"}`
	call(http.MethodPost, b, "pod-b", "", managed, http.StatusNotFound)
	pods.runtimeVersion = customruntime.Version
	assertDefinitions(a, "pod-a", daily, "summary")
	pods.configuredMCP = []wire.MCPToolRef{lookup}
	pods.customMCP = true
	assertDefinitions(b, "pod-b", daily)
	call(http.MethodPost, b, "pod-b", "", managed, http.StatusNotFound)
	pods.thinkingLevel = true
	assertDefinitions(b, "pod-b", daily)
	overridden := call(http.MethodPost, b, "pod-b", "", managed, http.StatusConflict)
	if strings.TrimSpace(overridden.Body.String()) != `{"code":"worker_tool_policy_overrides_unavailable"}` {
		t.Fatalf("MCP policy override error = %s", overridden.Body)
	}
	pods.policyOverrides = true
	askOnly, err := store.CreateProfile(ctx, owner.ID, "ask-only", "", agentrun.ProfileContent{
		Name: "Ask only", Model: "offline/smoke", SystemInstructions: "Check the inventory.",
		ProfileCapabilities: agentrun.ProfileCapabilities{MCPTools: []wire.MCPToolRef{askOverride}},
	})
	if err != nil {
		t.Fatal(err)
	}
	assignHTTPTestProfile(t, store, owner.ID, b, askOnly.ID)
	options := call(http.MethodGet, b, "pod-b", "/definitions?includeCommands=false", "", http.StatusOK)
	if strings.Contains(options.Body.String(), `"commands"`) || !strings.Contains(options.Body.String(), `"on-call"`) || len(pods.discoveries) != 0 {
		t.Fatalf("model options fetched or exposed commands: %s", options.Body)
	}
	filtered := call(http.MethodGet, b, "pod-b", "/definitions?definitionId="+daily, "", http.StatusOK)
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
	assertDefinitions(b, "pod-b", daily, personal.ID)
	assertDefinitions(a, "pod-a", daily, "summary")
	assertDefinitions(otherWorker, "pod-other", personal.ID)
	assertDefinitions(c, "pod-c")
	call(http.MethodPost, c, "pod-c", "", managed, http.StatusNotFound)
	if len(pods.discoveries) != 2 || !slices.Equal(pods.discoveries[0], []wire.MCPToolRef{allowOverride}) ||
		!slices.Equal(pods.discoveries[1], []wire.MCPToolRef{allowOverride}) {
		t.Fatalf("only selected allow should be probed once per compatible menu: %+v", pods.discoveries)
	}
	pods.customMCP = false
	assertDefinitions(b, "pod-b", daily, personal.ID)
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
	}
	updated, err := store.PublishProfile(ctx, owner.ID, personal.ID, personal.Revision, updatedContent)
	if err != nil {
		t.Fatal(err)
	}
	pods.thinkingLevel = true
	wantThinking[b] = json.RawMessage(`"auto"`)
	assertDefinitions(b, "pod-b", daily, personal.ID)
	assertDefinitions(otherWorker, "pod-other", personal.ID)
	updatedContent.ThinkingLevel = ""
	if _, err := store.PublishProfile(ctx, owner.ID, personal.ID, updated.Revision, updatedContent); err != nil {
		t.Fatal(err)
	}
	pods.thinkingLevel = false
	delete(wantThinking, b)
	assertDefinitions(b, "pod-b", daily, personal.ID)
	if err := store.SetProfileAssignment(ctx, owner.ID, b, personal.ID, false); err != nil {
		t.Fatal(err)
	}
	assertDefinitions(b, "pod-b", daily)
	for worker, want := range map[string]bool{a: true, b: true, c: false} {
		if offer, err := store.PaseoConversationHost(ctx, owner.ID, worker); err != nil || offer != want {
			t.Fatalf("Paseo provider eligibility for %s = %t, want %t: %v", worker, offer, want, err)
		}
	}
	pods.runtimeVersion = ""
	if replay := call(http.MethodPost, b, "pod-b", "", managed, http.StatusAccepted); replay.Body.String() != accepted.Body.String() {
		t.Fatalf("managed receipt changed after version loss: %s -> %s", accepted.Body, replay.Body)
	}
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
	firstCommand := `{"definitionId":"summary","input":"/mcp:mcp-000000000000000000000001:lookup","messageId":"command-draft","workspaceId":"original-workspace"}`
	followCommand := `{"messageId":"command-next","input":"/mcp:mcp-000000000000000000000001:lookup"}`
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
	pods.runtimeVersion = customruntime.LegacyVersion
	call(http.MethodPost, b, "pod-b", "/command-turns", native, http.StatusConflict)
	pods.runtimeVersion = customruntime.Version
	call(http.MethodPost, b, "pod-b", "/command-turns", strings.Replace(native, "/tool:read", "/tool:bash", 1), http.StatusConflict)
	nativeAccepted := call(http.MethodPost, b, "pod-b", "/command-turns", native, http.StatusAccepted)
	pods.runtimeVersion = customruntime.LegacyVersion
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
	if _, err := runs.Publish(ctx, owner.ID, "summary", agentrun.Definition{
		Model: "offline/smoke", SystemInstructions: "Summarize", Tools: []string{},
	}); err != nil {
		t.Fatal(err)
	}
	assignHTTPTestProfile(t, store, owner.ID, workerID, "summary")
	receipt, err := runs.StartConversation(ctx, agentrun.Scope{Owner: owner.ID, WorkerID: workerID, PodUID: "pod-99"}, "", agentrun.ConversationInput{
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

type fixtureConversationPods struct {
	uids            map[string]string
	commandsV2      bool
	runtimeVersion  string
	customMCP       bool
	thinkingLevel   bool
	policyOverrides bool
	configuredMCP   []wire.MCPToolRef
	publishedMCP    []wire.MCPToolRef
	discoveries     [][]wire.MCPToolRef
}

func (p *fixtureConversationPods) Target(context.Context, agentrun.Job) (agentrun.Target, error) {
	return nil, agentrun.ErrUnavailable
}

func (p *fixtureConversationPods) ConversationCapabilities(_ context.Context, scope agentrun.Scope) (agentrun.RunCapabilities, error) {
	if p.uids[scope.WorkerID] != scope.PodUID {
		return agentrun.RunCapabilities{}, agentrun.ErrPodReplaced
	}
	return agentrun.RunCapabilities{Report: true, CommandsV2: p.commandsV2, CustomRuntimeVersion: p.runtimeVersion, CustomMCPConfigured: p.customMCP, ThinkingLevel: p.thinkingLevel, PolicyOverrides: p.policyOverrides}, nil
}

func (p *fixtureConversationPods) AvailableManagedMCP(ctx context.Context, scope agentrun.Scope) ([]wire.MCPToolRef, error) {
	if _, err := p.ConversationCapabilities(ctx, scope); err != nil {
		return nil, err
	}
	return p.configuredMCP, nil
}

func (p *fixtureConversationPods) DiscoverManagedMCP(ctx context.Context, scope agentrun.Scope, refs []wire.MCPToolRef) ([]wire.MCPToolRef, error) {
	if _, err := p.ConversationCapabilities(ctx, scope); err != nil {
		return nil, err
	}
	p.discoveries = append(p.discoveries, slices.Clone(refs))
	return p.publishedMCP, nil
}

func (p *fixtureConversationPods) ReadPaseoPasswordGeneration(_ context.Context, id string) (string, string, error) {
	if p.uids[id] == "" {
		return "", "", environment.ErrObjectNotFound
	}
	return "", "fixture-password-generation", nil
}

func (p *fixtureConversationPods) ReadPaseoServerID(context.Context, string) (string, error) {
	return "", environment.ErrObjectNotFound
}

func (p *fixtureConversationPods) VerifyPaseoHistoryTarget(ctx context.Context, id string, _ environment.K8sRefs, pod string) error {
	_, err := p.ConversationCapabilities(ctx, agentrun.Scope{WorkerID: id, PodUID: pod})
	return err
}
