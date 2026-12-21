package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes/k8stest"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func provisionUpdateWorker(t *testing.T, operator environment.WorkerOperator, id string, pinned environment.ResidentCombination) environment.ObjectRefs {
	t.Helper()
	live, err := operator.Provision(t.Context(), environment.WorkerSpec{
		ContainerID: id, Name: id, Framework: "codex", Namespace: "agents", WorkerContent: true,
		Image:       environment.ImageSpec{Repository: pinned.Base.Repository, Tag: pinned.Base.Tag},
		AgentImages: map[string]environment.ImageSpec{"codex": {Repository: pinned.Agents["codex"].Repository, Tag: pinned.Agents["codex"].Tag}},
		SecretRefs:  []environment.SecretRef{{EnvVar: "PASEO_PASSWORD", SecretName: id + "-paseo-password", Key: "password"}},
		Resources:   environment.ResourceSpec{Requests: environment.ResourceValues{CPU: "250m", Memory: "512Mi"}, Limits: environment.ResourceValues{CPU: "2", Memory: "4Gi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return live
}

func TestResidentForceAdmissionRecordsManagementActor(t *testing.T) {
	ctx := t.Context()
	s := newTestServer(t, "test-token")
	store := fixtureStore(s)
	cluster := k8stest.NewTokenFixture(t)
	s.cfg.K8sNamespace = "agents"
	setHTTPTestCreator(s, newHTTPTestCreator(store, cluster.Client, nil, nil, s.cfg, nil))
	admin, err := s.accounts.Administrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	owner := createSessionFixtureUser(t, s, ctx, "owner")
	other := createSessionFixtureUser(t, s, ctx, "other")
	adminCookie := authenticatedFixtureCookie(t, s, admin)
	const id = "ctr-000000000001"
	initial := environment.ResidentCombination{Base: environment.ResidentImage{Repository: "ghcr.io/example/base", Tag: "baseline-v1.0"}, Agents: map[string]environment.ResidentImage{"codex": {Repository: "ghcr.io/example/codex", Tag: "baseline-v1.0"}}}
	refs, err := environment.CreationRefs(id, initial, "", false)
	if err != nil {
		t.Fatal(err)
	}
	refs.Complete = true
	raw, err := json.Marshal(refs)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterEnvironment(ctx, &environment.Container{ID: id, Name: id, Framework: "codex", OwnerUserID: owner.ID, CustomEnabled: true, Status: "running", K8sRefsJSON: string(raw)}); err != nil {
		t.Fatal(err)
	}
	live := provisionUpdateWorker(t, cluster.Client, id, initial)
	target := initial
	target.Base.Tag = "baseline-v2.0"
	if err := store.SetResidentCandidate(ctx, target); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateProfile(ctx, owner.ID, "summary", "", agentrun.ProfileContent{Name: "Summary", Model: "offline/summary", SystemInstructions: "summarize"}); err != nil {
		t.Fatal(err)
	}
	assignHTTPTestProfile(t, store, owner.ID, id, "summary")
	if _, _, err := store.AcceptAgentRun(ctx, owner.ID, agentrun.Submission{WorkerID: id, DefinitionID: "summary", RequestKey: "active", Input: "summarize"}, true); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", s.cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	payload, err := json.Marshal(map[string]any{"revision": 0, "target": target, "mode": "force"})
	if err != nil {
		t.Fatal(err)
	}
	post := func(t *testing.T, cookie *http.Cookie, management bool, want int) {
		t.Helper()
		req := httptest.NewRequest("POST", "http://console.example/v1/containers/"+id+"/runtime-update", bytes.NewReader(payload))
		req.AddCookie(cookie)
		req.Header.Set("Origin", "http://console.example")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "guarded")
		if management {
			req.Header.Set("X-AP-Context", "management")
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("force: want %d, got %d: %s", want, rec.Code, rec.Body)
		}
		if want != 202 {
			var revision, count int
			if err := db.QueryRow(`SELECT desired_revision,(SELECT count(*) FROM resident_updates WHERE container_id=containers.id) FROM containers WHERE id=?`, id).Scan(&revision, &count); err != nil || revision != 0 || count != 0 {
				t.Fatalf("rejected force changed revision=%d receipts=%d: %v", revision, count, err)
			}
		}
	}
	post(t, authenticatedFixtureCookie(t, s, other), false, 404)
	post(t, adminCookie, false, 404)
	for _, fault := range []string{"missing-volume", "foreign-volume", "missing-identity"} {
		t.Run(fault, func(t *testing.T) {
			cluster.DisruptRetainedResource(t, live, fault)
			post(t, adminCookie, true, 409)
		})
	}
	post(t, adminCookie, true, 202)
	var actor, mode string
	var count int
	if err := db.QueryRow(`SELECT actor_user_id,mode,active_run_count FROM resident_updates WHERE container_id=? AND idempotency_key='guarded'`, id).Scan(&actor, &mode, &count); err != nil || actor != admin.ID || mode != "force" || count != 1 {
		t.Fatalf("management receipt actor=%q mode=%q active=%d: %v", actor, mode, count, err)
	}
}

func TestResidentCandidateAuthAndIdempotentUpdateAdmission(t *testing.T) {
	s := newTestServer(t, "test-token")
	for _, method := range []string{"GET", "PUT"} {
		rec := doReq(t, s.Handler(), method, "/v1/resident-candidate", "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous candidate %s: %d", method, rec.Code)
		}
	}
	for _, path := range []string{"/v1/containers/resident/runtime-update"} {
		if rec := doReq(t, s.Handler(), "POST", path, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous instance operation: %d", rec.Code)
		}
	}
	for _, suffix := range []string{"runtime-update-check", "runtime-update-status"} {
		if rec := doReq(t, s.Handler(), "GET", "/v1/containers/resident/"+suffix, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous observation: %d", rec.Code)
		}
	}
	cluster := k8stest.NewTokenFixture(t)
	operator := cluster.Client
	s.cfg.K8sNamespace = "agents"
	setHTTPTestCreator(s, newHTTPTestCreator(fixtureStore(s), operator, nil, nil, s.cfg, nil))
	first := `{"customOmpVersion":"1","base":{"repository":"ghcr.io/lorelum/agent-platform/resident-worker","tag":"baseline-v4.0"},"agents":{"codex":{"repository":"ghcr.io/lorelum/agent-platform/codex-assets","tag":"baseline-v4.0"},"omp":{"repository":"ghcr.io/lorelum/agent-platform/omp-assets","tag":"baseline-v4.0"}}}`
	next := strings.ReplaceAll(first, "baseline-v4.0", "baseline-v5.0")
	if rec := doBodyReq(t, s.Handler(), "PUT", "/v1/resident-candidate", "test-token", first); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "customOmpVersion") {
		t.Fatalf("legacy candidate must be accepted without echoing the retired capability: %d %s", rec.Code, rec.Body.String())
	}
	mixed := doBodyReq(t, s.Handler(), "PUT", "/v1/resident-candidate", "test-token", strings.Replace(first, "baseline-v4.0", "baseline-v5.0", 1))
	if mixed.Code != http.StatusBadRequest || decodeError(t, mixed).Error.Code != "INVALID_ARGUMENT" {
		t.Fatalf("unverified mixed publication admitted: %d %s", mixed.Code, mixed.Body.String())
	}
	if unchanged, err := fixtureStore(s).GetResidentCandidate(context.Background()); err != nil || unchanged.Base.Tag != "baseline-v4.0" {
		t.Fatalf("rejected mixture changed the complete candidate: %+v err=%v", unchanged, err)
	}
	for _, body := range []string{`{"tag":"baseline-v4.0","agents":{}}`, `{}`, strings.Replace(first, "customOmpVersion", "unknownCapability", 1)} {
		if rec := doBodyReq(t, s.Handler(), "PUT", "/v1/resident-candidate", "test-token", body); rec.Code != http.StatusBadRequest {
			t.Fatalf("obsolete or incomplete registration admitted: %d %s", rec.Code, rec.Body.String())
		}
	}
	ctx := context.Background()
	admin, err := s.accounts.Administrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ctx = accounts.WithAccess(ctx, accounts.Access{ActorID: admin.ID, OwnerID: admin.ID})
	accepted, _, err := fixtureStore(s).CreateContainerIdempotent(ctx, &usecase.CreateEnvironmentInput{Container: environment.Container{ID: "resident", Name: "resident", Framework: "codex"}, ResidentAgents: []string{"codex"}}, "create", "hash", 0)
	if err != nil {
		t.Fatal(err)
	}
	var refs environment.K8sRefs
	if err := json.Unmarshal([]byte(accepted.K8sRefsJSON), &refs); err != nil {
		t.Fatal(err)
	}
	if refs.Combination.Base.Tag != "baseline-v4.0" || refs.Combination.Agents["codex"].Tag != "baseline-v4.0" || len(refs.Combination.Agents) != 1 {
		t.Fatalf("failed publication replaced candidate or extra agent was installed: %+v", refs.Combination)
	}
	live := provisionUpdateWorker(t, operator, accepted.ID, *refs.Combination)
	refs.Complete = true
	if err := fixtureStore(s).SetK8sRefs(ctx, accepted.ID, refs); err != nil {
		t.Fatal(err)
	}
	if err := fixtureStore(s).SetContainerStatus(ctx, accepted.ID, "released"); err != nil {
		t.Fatal(err)
	}
	if rec := doBodyReq(t, s.Handler(), "PUT", "/v1/resident-candidate", "test-token", next); rec.Code != http.StatusOK {
		t.Fatalf("next candidate: %d %s", rec.Code, rec.Body.String())
	}
	var publishedNext environment.ResidentCombination
	if err := json.Unmarshal([]byte(next), &publishedNext); err != nil {
		t.Fatal(err)
	}
	target, err := publishedNext.ForAgents([]string{"codex"})
	if err != nil {
		t.Fatal(err)
	}
	rec := doReq(t, s.Handler(), "GET", "/v1/containers/resident/runtime-update-check", "test-token")
	var check usecase.ResidentUpdateCheck
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &check) != nil ||
		check.Status != "available" || !environment.SameResidentCombination(check.Target, target) || check.Preflight.ReleaseDrain != "pending" || check.Preflight.NativeWork != "unobserved" || len(check.Preflight.ImageChanges) != 2 {
		t.Fatalf("check did not project the registered candidate onto the existing Agent set: %d %s", rec.Code, rec.Body.String())
	}
	update := func(key string, request map[string]any) *httptest.ResponseRecorder {
		encoded, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "/v1/containers/resident/runtime-update", bytes.NewReader(encoded))
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	for _, mode := range []string{"force", "reject_if_busy"} {
		if rec := update("pending", map[string]any{"revision": 0, "target": target, "mode": mode}); rec.Code != 409 {
			t.Fatalf("pending release %s: %d %s", mode, rec.Code, rec.Body.String())
		}
	}
	preflight := func(t *testing.T, drain string) *bool {
		t.Helper()
		rec := doReq(t, s.Handler(), "GET", "/v1/containers/resident/runtime-update-check", "test-token")
		var result usecase.ResidentUpdateCheck
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Preflight.ReleaseDrain != drain {
			t.Fatalf("want drain=%s: %d %s", drain, rec.Code, rec.Body)
		}
		return result.Preflight.PodReplacement
	}
	t.Run("running", func(t *testing.T) {
		if err := fixtureStore(s).SetContainerStatus(ctx, accepted.ID, "running"); err != nil {
			t.Fatal(err)
		}
		cluster.AddResidentPod(t, live, false)
		if replace := preflight(t, "not_applicable"); replace == nil || !*replace {
			t.Fatal("missing Pod replacement warning")
		}
	})
	if err := fixtureStore(s).SetContainerStatus(ctx, accepted.ID, "released"); err != nil {
		t.Fatal(err)
	}
	if err := operator.Scale(ctx, live, 0); err != nil {
		t.Fatal(err)
	}
	for _, drain := range []string{"pending", "unknown"} {
		t.Run(drain, func(t *testing.T) {
			if drain == "pending" {
				cluster.AddResidentPod(t, live, true)
			} else {
				setHTTPTestCreator(s, newHTTPTestCreator(fixtureStore(s), nil, nil, nil, s.cfg, nil))
				defer setHTTPTestCreator(s, newHTTPTestCreator(fixtureStore(s), operator, nil, nil, s.cfg, nil))
			}
			if replace := preflight(t, drain); drain == "unknown" && replace != nil {
				t.Fatal("unavailable observation reported known impact")
			}
			if rec := update("force-"+drain, map[string]any{"revision": 0, "target": target, "mode": "force"}); rec.Code != 409 {
				t.Fatalf("force without observed drain: %d %s", rec.Code, rec.Body)
			}
		})
	}
	if replace := preflight(t, "drained"); replace == nil || *replace {
		t.Fatal("drained Worker should not replace a Pod")
	}
	for _, retired := range []map[string]any{
		{"revision": 0, "target": target, "mode": "invalid"},
		{"revision": 0, "target": target, "mode": nil},
		{"revision": 0, "target": target, "mode": ""},
		{"revision": 0, "target": target, "maintenance": true},
		{"revision": 0, "target": target, "ompConfigId": "omp-selected"},
	} {
		if rec := update("retired", retired); rec.Code != http.StatusBadRequest {
			t.Fatalf("retired update selection accepted: %d %s", rec.Code, rec.Body.String())
		}
	}
	if rec := update("", map[string]any{"revision": 0, "target": target}); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing key: %d", rec.Code)
	}
	if rec := update("op", map[string]any{"revision": 0}); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing confirmed target: %d", rec.Code)
	}
	target.Base.Tag = "baseline-v6.0"
	if rec := update("changed", map[string]any{"revision": 1, "target": target}); rec.Code != http.StatusConflict {
		t.Fatalf("stale instance revision accepted: %d", rec.Code)
	}
	target.Base.Tag = "baseline-v5.0"
	if rec := update("op", map[string]any{"revision": 0, "target": struct {
		environment.ResidentCombination
		LegacyVersion string `json:"customOmpVersion"`
	}{target, "1"}}); rec.Code != http.StatusAccepted {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	if rec := update("op", map[string]any{"revision": 0, "target": target, "mode": "force"}); rec.Code != 409 {
		t.Fatalf("mode changed on replay: %d", rec.Code)
	}
	for _, status := range []string{"released", "running"} {
		if err := fixtureStore(s).SetContainerStatus(ctx, accepted.ID, status); err != nil {
			t.Fatal(err)
		}
		for _, capability := range []string{"", "1"} {
			metadata := publishedNext
			metadata.MCPVersion = capability
			if err := fixtureStore(s).SetResidentCandidate(ctx, metadata); err != nil {
				t.Fatal(err)
			}
			rec := doReq(t, s.Handler(), "GET", "/v1/containers/resident/runtime-update-check", "test-token")
			var check usecase.ResidentUpdateCheck
			if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &check) != nil || check.Status != "no_update" || check.Target.MCPVersion != capability || len(check.Preflight.ImageChanges) != 0 {
				t.Fatalf("same images %s: %s", status, rec.Body)
			}
			for _, mode := range []string{"reject_if_busy", "force"} {
				if rec := update("same", map[string]any{"revision": 1, "target": check.Target, "mode": mode}); rec.Code != 409 {
					t.Fatalf("same image %s mode=%s mcp=%q: %d %s", status, mode, capability, rec.Code, rec.Body)
				}
			}
		}
	}
	if err := fixtureStore(s).SetContainerStatus(ctx, accepted.ID, "released"); err != nil {
		t.Fatal(err)
	}
	if rec := doBodyReq(t, s.Handler(), "PUT", "/v1/resident-candidate", "test-token", first); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	target.Base.Tag = "baseline-v6.0"
	if rec := update("op", map[string]any{"revision": 0, "target": target}); rec.Code != http.StatusConflict {
		t.Fatalf("replay changed its target: %d", rec.Code)
	}
	target.Base.Tag = "baseline-v5.0"
	if rec := update("op", map[string]any{"revision": 0, "target": target}); rec.Code != http.StatusAccepted {
		t.Fatalf("replay: %d %s", rec.Code, rec.Body.String())
	}
	current, err := fixtureStore(s).GetContainer(ctx, accepted.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(current.K8sRefsJSON), &refs); err != nil {
		t.Fatal(err)
	}
	if current.Status != "released" || current.DesiredRevision != 1 || refs.Combination.Base.Tag != "baseline-v5.0" || refs.Combination.Agents["codex"].Tag != "baseline-v5.0" {
		t.Fatalf("HTTP replay changed accepted target: %+v %+v", current, refs)
	}
	if err := fixtureStore(s).SetContainerFailure(ctx, accepted.ID, environment.FailureReasonReadyTimeout); err != nil {
		t.Fatal(err)
	}
	if err := fixtureStore(s).SetResidentCandidate(ctx, publishedNext); err != nil {
		t.Fatal(err)
	}
	recovery := map[string]any{"revision": 1, "target": target}
	for range 2 {
		rec := update("recover", recovery)
		var detail struct {
			Status  string `json:"status"`
			Version int64  `json:"version"`
		}
		if rec.Code != 202 || json.Unmarshal(rec.Body.Bytes(), &detail) != nil || detail.Status != "creating" || detail.Version != 2 {
			t.Fatalf("same image recovery: %d %s", rec.Code, rec.Body.String())
		}
	}
	recovered, err := fixtureStore(s).GetContainer(ctx, accepted.ID)
	if err != nil || recovered.Status != "creating" || recovered.DesiredRevision != 2 || recovered.FailureReason != "" {
		t.Fatalf("recovery not durable: %+v %v", recovered, err)
	}
}

func TestResidentAgentsMetadataAndRolePermissions(t *testing.T) {
	s := newTestServer(t, "test-token")
	if rec := doReq(t, s.Handler(), http.MethodGet, "/v1/resident-agents", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous GET /v1/resident-agents = %d, want 401", rec.Code)
	}

	ctx := context.Background()
	user := createSessionFixtureUser(t, s, ctx, "member-user")
	cookie := authenticatedFixtureCookie(t, s, user)

	req := httptest.NewRequest(http.MethodGet, "http://console.example.test/v1/resident-agents", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("user GET /v1/resident-agents = %d %s", rec.Code, rec.Body.String())
	}
	raw := rec.Body.String()
	for _, internalField := range []string{"allowAdopt", "volumeName", "mountPath", "stateVolume", "claimSuffix"} {
		if strings.Contains(raw, internalField) {
			t.Fatalf("GET /v1/resident-agents leaked internal field %q: %s", internalField, raw)
		}
	}
	var payload struct {
		Items []struct {
			ID           string `json:"id"`
			DisplayName  string `json:"displayName"`
			Capabilities struct {
				Instructions bool `json:"instructions"`
				MCP          bool `json:"mcp"`
				Plugins      bool `json:"plugins"`
			} `json:"capabilities"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Items) != 2 || payload.Items[0].ID != "codex" || payload.Items[1].ID != "omp" {
		t.Fatalf("unexpected resident agents order/content: %+v", payload.Items)
	}
	if !payload.Items[0].Capabilities.Instructions || !payload.Items[0].Capabilities.MCP || !payload.Items[0].Capabilities.Plugins {
		t.Fatalf("unexpected codex capabilities: %+v", payload.Items[0].Capabilities)
	}

	// Same-origin PUT /v1/resident-candidate by a normal user must fail with 403
	// from admin authorization, not CSRF rejection.
	validBody := `{"base":{"repository":"ghcr.io/lorelum/agent-platform/resident-worker","tag":"baseline-v4.0"},"agents":{"codex":{"repository":"ghcr.io/lorelum/agent-platform/codex-assets","tag":"baseline-v4.0"},"omp":{"repository":"ghcr.io/lorelum/agent-platform/omp-assets","tag":"baseline-v4.0"}}}`
	putReq := httptest.NewRequest(http.MethodPut, "http://console.example.test/v1/resident-candidate", strings.NewReader(validBody))
	putReq.Host = "console.example.test"
	putReq.Header.Set("Origin", "http://console.example.test")
	putReq.Header.Set("Content-Type", "application/json")
	putReq.AddCookie(cookie)
	putRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusForbidden {
		t.Fatalf("same-origin user PUT /v1/resident-candidate = %d %s, want 403", putRec.Code, putRec.Body.String())
	}
	if code := decodeError(t, putRec).Error.Code; code != "FORBIDDEN" {
		t.Fatalf("expected FORBIDDEN from admin auth, got %q (%s)", code, putRec.Body.String())
	}
}
