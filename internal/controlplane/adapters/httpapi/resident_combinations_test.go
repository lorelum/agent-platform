package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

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
	setHTTPTestCreator(s, newHTTPTestCreator(fixtureStore(s), nil, nil, nil, s.cfg, nil))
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
		check.Status != "available" || !environment.SameResidentCombination(check.Target, target) {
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
	for _, retired := range []map[string]any{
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
