package httpapi

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
)

func TestCustomProfileHTTPRevisionAssignmentAndProbe(t *testing.T) {
	s := newTestServer(t, "")
	store := fixtureStore(s)
	ctx := t.Context()
	owner := createSessionFixtureUser(t, s, ctx, "operator492")
	stranger := createSessionFixtureUser(t, s, ctx, "outside492")
	cookie, other := authenticatedFixtureCookie(t, s, owner), authenticatedFixtureCookie(t, s, stranger)
	const worker = "ctr-000000000492"
	const disabled = "ctr-000000000493"
	const disabledPath = "/v1/containers/" + disabled
	if err := store.RegisterEnvironment(ctx, &environment.Container{ID: disabled, Name: "disabled", Framework: "omp", Status: "running", OwnerUserID: owner.ID}); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterEnvironment(ctx, &environment.Container{ID: worker, Name: "my-worker", Framework: "omp", Status: "running", OwnerUserID: owner.ID, CustomEnabled: true}); err != nil {
		t.Fatal(err)
	}
	pods := &fixtureConversationPods{uids: map[string]string{worker: "unavailable-pod"}}
	s.agentRuns = agentrun.New(store, pods, slog.New(slog.DiscardHandler))
	request := func(who *http.Cookie, method, path string, body any, status int) []byte {
		t.Helper()
		rec := accountRequestTest(s, method, path, who, body)
		if rec.Code != status {
			t.Fatalf("%s %s: got %d %s, want %d", method, path, rec.Code, rec.Body, status)
		}
		return rec.Body.Bytes()
	}
	const profiles = "/v1/custom-agent-profiles"
	const id = "on-call"
	const profile = profiles + "/" + id
	const runtime = "/v1/containers/" + worker + "/custom-agent-runtime"
	const assigned = "/v1/containers/" + worker + "/custom-agent-profiles"
	request(nil, "GET", profiles, nil, 401)
	input := map[string]any{"id": id, "fromPresetId": "ap-daily-report", "name": "值班", "model": "offline/duty", "systemInstructions": "original instructions"}
	for _, invalid := range []any{"", nil, "inherit", "HIGH", 1} {
		input["thinkingLevel"] = invalid
		request(cookie, "POST", profiles, input, 422)
	}
	input["thinkingLevel"] = "high"
	input["tools"] = []string{"save_report"}
	input["toolPolicies"] = map[string]string{}
	request(cookie, "POST", profiles, input, 422)
	input["toolPolicies"] = map[string]string{"save_report": "ask"}
	input["mcpTools"] = []map[string]string{{"sourceId": customruntime.MCPSourceID, "toolName": customruntime.MCPToolName, "policy": "deny"}}
	var original agentrun.Profile
	if err := json.Unmarshal(request(cookie, "POST", profiles, input, 201), &original); err != nil || original.Source != "mine" || original.Revision != 1 || original.ContentID == "" || original.ThinkingLevel != "high" {
		t.Fatalf("create from preset: %+v, %v", original, err)
	}
	if original.ToolPolicies["save_report"] != "ask" || len(original.MCPTools) != 1 || original.MCPTools[0].Policy != "deny" {
		t.Fatalf("create dropped explicit policy overrides: %+v", original.ProfileCapabilities)
	}
	list := string(request(cookie, "GET", profiles+"?source=mine", nil, 200))
	if !strings.Contains(list, original.ContentID) || !strings.Contains(list, `"thinkingLevel":"high"`) || strings.Contains(list, "systemInstructions") || strings.Contains(list, "ap-daily-report") {
		t.Fatalf("profile summaries exposed full instructions or wrong source: %s", list)
	}
	request(other, "GET", profile, nil, 404)
	request(other, "GET", runtime, nil, 404)
	request(cookie, "PUT", disabledPath+"/custom-agent-runtime", map[string]bool{"enabled": true}, 405)
	request(cookie, "PUT", disabledPath+"/custom-agent-profiles/"+id, nil, 409)
	var state agentrun.CustomRuntimeState
	if err := json.Unmarshal(request(cookie, "GET", runtime, nil, 200), &state); err != nil || !state.Enabled || state.State != "waiting_for_worker" || state.ObservedVersion != "" {
		t.Fatalf("unreachable Worker reported ready: %+v, %v", state, err)
	}
	for range 2 {
		request(cookie, "PUT", assigned+"/"+id, nil, 204)
	}
	var fromWorker, fromProfile []agentrun.Assignment
	if err := json.Unmarshal(request(cookie, "GET", assigned, nil, 200), &fromWorker); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(request(cookie, "GET", profile+"/workers", nil, 200), &fromProfile); err != nil || len(fromWorker) != 1 || len(fromProfile) != 1 || fromWorker[0] != fromProfile[0] || fromProfile[0].ProfileID != id || fromProfile[0].WorkerID != worker {
		t.Fatalf("inconsistent add/read: %+v, %+v, %v", fromWorker, fromProfile, err)
	}
	// Omitting an override on the next revision restores the SDK default.
	update := map[string]any{"baseRevision": 1, "name": original.Name, "model": original.Model, "systemInstructions": original.SystemInstructions}
	request(cookie, "POST", profile+"/versions", update, 201)
	request(cookie, "POST", profile+"/versions", update, 409)
	raw := agentrun.Definition{Model: "offline/raw", Tools: []string{}, SystemInstructions: "replace using raw API"}
	request(cookie, "POST", "/v1/agent-definitions/"+id+"/versions", raw, 409)
	request(cookie, "POST", "/v1/agent-definitions/ap-daily-report/versions", raw, 409)
	var historical agentrun.Profile
	if err := json.Unmarshal(request(cookie, "GET", profile+"/versions/1", nil, 200), &historical); err != nil || historical.ContentID != original.ContentID || historical.SystemInstructions != original.SystemInstructions || historical.Name != original.Name || historical.ThinkingLevel != "high" {
		t.Fatalf("revision overwritten: %+v, %v", historical, err)
	}
	var history []agentrun.Profile
	if err := json.Unmarshal(request(cookie, "GET", profile+"/versions", nil, 200), &history); err != nil || len(history) != 2 || history[0].Revision != 2 || history[0].ThinkingLevel != "" || history[0].ContentID == historical.ContentID || !reflect.DeepEqual(history[1], historical) || !reflect.DeepEqual(history[0].ProfileCapabilities, historical.ProfileCapabilities) {
		t.Fatalf("revision history: %+v, %v", history, err)
	}
	update["baseRevision"] = 2
	update["toolPolicies"] = map[string]string{"save_report": "deny"}
	update["mcpTools"] = []map[string]string{{"sourceId": customruntime.MCPSourceID, "toolName": customruntime.MCPToolName, "policy": "ask"}}
	request(cookie, "POST", profile+"/versions", update, 201)
	var updated agentrun.Profile
	if err := json.Unmarshal(request(cookie, "GET", profile, nil, 200), &updated); err != nil || updated.Revision != 3 ||
		updated.ContentID == history[0].ContentID || updated.ToolPolicies["save_report"] != "deny" || len(updated.MCPTools) != 1 || updated.MCPTools[0].Policy != "ask" {
		t.Fatalf("published overrides did not produce a distinct effective revision: %+v, %v", updated, err)
	}
	pods.uids[worker] = ""
	pods.runtimeVersion = "different-runtime"
	if err := json.Unmarshal(request(cookie, "GET", runtime, nil, 200), &state); err != nil || state.State != "incompatible" || state.ObservedVersion != pods.runtimeVersion {
		t.Fatalf("mismatched observed version: %+v, %v", state, err)
	}
	capabilityWithRuntime := func(path, kind string) (customruntime.Capability, *agentrun.CustomRuntimeState) {
		t.Helper()
		var payload struct {
			customruntime.ResourceCatalog
			Runtime *agentrun.CustomRuntimeState `json:"runtime"`
		}
		if err := json.Unmarshal(request(cookie, "GET", path, nil, 200), &payload); err != nil {
			t.Fatal(err)
		}
		for _, c := range payload.Capabilities {
			if c.Kind == kind {
				return c, payload.Runtime
			}
		}
		t.Fatalf("missing %s entry for %s", kind, path)
		return customruntime.Capability{}, payload.Runtime
	}
	capability := func(path, kind string) customruntime.Capability {
		t.Helper()
		c, _ := capabilityWithRuntime(path, kind)
		return c
	}
	if tool, rt := capabilityWithRuntime(runtime+"/capabilities", "tool"); tool.Status != "unconfirmed" || rt == nil || rt.State != "incompatible" || rt.ObservedVersion != pods.runtimeVersion {
		t.Fatalf("unverified tool/runtime: tool=%+v runtime=%+v", tool, rt)
	}
	pods.uids[worker] = "unavailable-pod"
	if tool, rt := capabilityWithRuntime(runtime+"/capabilities", "tool"); tool.Status != "unconfirmed" || rt == nil || rt.State != "waiting_for_worker" {
		t.Fatalf("unreachable Worker confirmed tool/runtime: tool=%+v runtime=%+v", tool, rt)
	}
	pods.uids[worker] = ""
	pods.runtimeVersion = customruntime.Version
	if err := json.Unmarshal(request(cookie, "GET", runtime, nil, 200), &state); err != nil || state.State != "ready" || state.ObservedVersion != customruntime.Version {
		t.Fatalf("matching observed version: %+v, %v", state, err)
	}
	tool, rt := capabilityWithRuntime(runtime+"/capabilities", "tool")
	if tool.Status != "installed" || tool.Policy != "allow" || capability(runtime+"/capabilities", "mcp").Status != "unconfigured" {
		t.Fatal("installed report tool and unverified MCP config must remain distinct")
	}
	if rt == nil || !rt.Enabled || rt.State != "ready" || rt.ObservedVersion != customruntime.Version {
		t.Fatalf("capabilities probe did not return live runtime state: %+v", rt)
	}
	var declared customruntime.ResourceCatalog
	if err := json.Unmarshal(request(cookie, "GET", "/v1/custom-agent-runtime/catalog", nil, 200), &declared); err != nil {
		t.Fatal(err)
	}
	for name, version := range map[string]string{"daily-report": "daily-report/v1", "save_report": "save_report/v1", "lookup": "2025-03-26"} {
		if !slices.ContainsFunc(declared.Capabilities, func(c customruntime.Capability) bool {
			return c.Name == name && c.Version == version && c.Status == "declared"
		}) {
			t.Fatalf("catalog missing declared %s version %s: %+v", name, version, declared.Capabilities)
		}
	}
	request(cookie, "PUT", runtime, map[string]bool{"enabled": false}, 405)
	if tool := capability(disabledPath+"/custom-agent-runtime/capabilities", "tool"); tool.Status != "unconfirmed" {
		t.Fatalf("disabled Worker confirmed tool: %+v", tool)
	}
	if got := string(request(cookie, "GET", profile+"/workers", nil, 200)); !strings.Contains(got, worker) {
		t.Fatalf("rejected runtime change discarded assignment: %s", got)
	}
	const impactPath = profile + "/deletion-impact"
	const deletePath = profile + "?baseRevision=3"
	request(nil, "DELETE", deletePath, nil, 401)
	request(other, "GET", impactPath, nil, 404)
	request(other, "DELETE", deletePath, nil, 404)
	request(cookie, "DELETE", profile, nil, 422)
	var impact agentrun.ProfileDeletionImpact
	if err := json.Unmarshal(request(cookie, "GET", impactPath, nil, 200), &impact); err != nil || impact.Revision != updated.Revision || len(impact.Workers) != 1 || impact.Workers[0].WorkerID != worker {
		t.Fatalf("deletion impact: %+v, %v", impact, err)
	}
	request(cookie, "DELETE", deletePath, nil, 409)
	for range 2 {
		request(cookie, "DELETE", assigned+"/"+id, nil, 204)
	}
	if got := strings.TrimSpace(string(request(cookie, "GET", profile+"/workers", nil, 200))); got != "[]" {
		t.Fatalf("removed assignment still listed: %s", got)
	}
	request(cookie, "DELETE", profile+"?baseRevision=1", nil, 409)
	request(cookie, "DELETE", deletePath, nil, 204)
	request(cookie, "GET", profile, nil, 404)
	request(cookie, "GET", impactPath, nil, 404)
	request(cookie, "PUT", assigned+"/"+id, nil, 404)
	request(cookie, "POST", profile+"/versions", update, 404)
	request(cookie, "POST", profiles, input, 409)
	if deletedList := strings.TrimSpace(string(request(cookie, "GET", profiles+"?source=mine", nil, 200))); deletedList != "[]" {
		t.Fatalf("deleted profile still listed: %s", deletedList)
	}
	// The count is live assignment state, not part of the revision evidence.
	historical.WorkerCount = 0
	var evidence agentrun.Profile
	if err := json.Unmarshal(request(cookie, "GET", profile+"/versions/1", nil, 200), &evidence); err != nil || !reflect.DeepEqual(evidence, historical) {
		t.Fatalf("deletion changed immutable revision: %+v, %v", evidence, err)
	}
	request(other, "GET", profile+"/versions/1", nil, 404)
	request(other, "POST", profiles, input, 201)

	official := profiles + "/ap-daily-report"
	request(cookie, "GET", official+"/deletion-impact", nil, 409)
	request(cookie, "DELETE", official+"?baseRevision=1", nil, 409)
	request(cookie, "POST", official+"/adopt", map[string]any{"baseRevision": 0, "officialVersion": agentrun.DailyReportProfile().AvailableVersion}, 200)
	request(cookie, "DELETE", official+"?baseRevision=1", nil, 409)
}

func TestProfileHTTPSelectionNullOmittedAndEmpty(t *testing.T) {
	s := newTestServer(t, "")
	ctx := t.Context()
	store := fixtureStore(s)
	s.agentRuns = agentrun.New(store, nil, slog.New(slog.DiscardHandler))
	cookie := authenticatedFixtureCookie(t, s, createSessionFixtureUser(t, s, ctx, "selection-owner"))
	const profiles = "/v1/custom-agent-profiles"
	const profile = profiles + "/shell-agent"
	body := map[string]any{"id": "shell-agent", "model": "offline/test", "name": "shell agent", "systemInstructions": "test", "nativeTools": []string{"bash"}}
	request := func(method, path string, input any, status int) []byte {
		t.Helper()
		res := accountRequestTest(s, method, path, cookie, input)
		if res.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, res.Code, res.Body)
		}
		return res.Body.Bytes()
	}
	assertRevision := func(rev int64, tools ...string) {
		t.Helper()
		var got agentrun.Profile
		if err := json.Unmarshal(request("GET", profile, nil, 200), &got); err != nil || got.Revision != rev || !slices.Equal(got.NativeTools, tools) {
			t.Fatalf("revision=%d nativeTools=%v err=%v", got.Revision, got.NativeTools, err)
		}
	}
	request("POST", profiles, body, 201)
	assertRevision(1, "bash")
	delete(body, "id")
	delete(body, "nativeTools")
	body["baseRevision"] = 1
	for _, field := range []string{"nativeTools", "tools", "toolPolicies", "skills", "mcpTools"} {
		body[field] = nil
		request("POST", profile+"/versions", body, 422)
		assertRevision(1, "bash")
		delete(body, field)
	}
	request("POST", profile+"/versions", body, 201)
	assertRevision(2, "bash")
	body["baseRevision"], body["nativeTools"] = 2, []string{}
	request("POST", profile+"/versions", body, 201)
	assertRevision(3)
}

func TestCustomProfileWrongMethodReturnsJSONEnvelope(t *testing.T) {
	s := newTestServer(t, "")
	ctx := t.Context()
	cookie := authenticatedFixtureCookie(t, s, createSessionFixtureUser(t, s, ctx, "method-owner"))

	unauth := accountRequestTest(s, http.MethodPut, "/v1/custom-agent-profiles", nil, nil)
	if unauth.Code != http.StatusUnauthorized || decodeError(t, unauth).Error.Code != "UNAUTHORIZED" {
		t.Fatalf("unauthenticated wrong method: %d %s", unauth.Code, unauth.Body.String())
	}

	for _, tc := range []struct {
		method, path, allow string
	}{
		{http.MethodPut, "/v1/custom-agent-profiles", "GET, POST"},
		{http.MethodPatch, "/v1/custom-agent-profiles/on-call", "DELETE, GET"},
		{http.MethodPost, "/v1/custom-agent-profiles/on-call/deletion-impact", "GET"},
		{http.MethodPut, "/v1/containers/ctr-000000000492/custom-agent-runtime", "GET"},
		{http.MethodPost, "/v1/containers/ctr-000000000492/custom-agent-runtime/capabilities", "GET"},
	} {
		rec := accountRequestTest(s, tc.method, tc.path, cookie, nil)
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != tc.allow {
			t.Fatalf("%s %s: status=%d Allow=%q body=%s", tc.method, tc.path, rec.Code, rec.Header().Get("Allow"), rec.Body.String())
		}
		if got := decodeError(t, rec); got.Error.Code != "INVALID_ARGUMENT" || got.Error.Status != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s: error=%+v", tc.method, tc.path, got.Error)
		}
	}
}
