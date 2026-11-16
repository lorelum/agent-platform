package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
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
	for _, path := range []string{"/v1/containers/resident/runtime-update", "/v1/containers/resident/facts"} {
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
	if rec := doBodyReq(t, s.Handler(), "PUT", "/v1/resident-candidate", "test-token", `{"baseTag":"baseline-v4.0","codexTag":"baseline-v4.0","ompTag":"baseline-v4.0"}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("registration without release credential accepted: %d %s", rec.Code, rec.Body.String())
	}
	first := `{"base":{"repository":"ghcr.io/example/resident-worker","tag":"baseline-v4.0"},"agents":{"codex":{"repository":"ghcr.io/example/codex-assets","tag":"baseline-v4.0"},"omp":{"repository":"ghcr.io/example/omp-assets","tag":"baseline-v4.0"}}}`
	next := strings.ReplaceAll(first, "baseline-v4.0", "baseline-v5.0")
	var publishedFirst, publishedNext, publishedThird environment.ResidentCombination
	if err := json.Unmarshal([]byte(first), &publishedFirst); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(next), &publishedNext); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(strings.ReplaceAll(first, "baseline-v4.0", "baseline-v6.0")), &publishedThird); err != nil {
		t.Fatal(err)
	}
	publishedNext.LarkVersion = "1.0.99"
	s.creator.SetResidentReleaseSource(func(_ context.Context, tag string) (environment.ResidentRelease, error) {
		switch tag {
		case "baseline-v4.0":
			return environment.ResidentRelease{Tag: tag, Combination: publishedFirst}, nil
		case "", "baseline-v5.0":
			return environment.ResidentRelease{Tag: "baseline-v5.0", Combination: publishedNext}, nil
		case "baseline-v6.0":
			return environment.ResidentRelease{Tag: tag, Combination: publishedThird}, nil
		default:
			return environment.ResidentRelease{}, errors.New("publication unavailable")
		}
	})
	mixed := doBodyReq(t, s.Handler(), "PUT", "/v1/resident-candidate", "test-token", `{"baseTag":"baseline-v4.0","codexTag":"baseline-v5.0","ompTag":"baseline-v6.0"}`)
	var mixedCandidate environment.ResidentCombination
	if mixed.Code != http.StatusOK || json.Unmarshal(mixed.Body.Bytes(), &mixedCandidate) != nil {
		t.Fatalf("mixed registration failed: %d %s", mixed.Code, mixed.Body.String())
	}
	if mixedCandidate.Base.Tag != "baseline-v4.0" || mixedCandidate.Agents["codex"].Tag != "baseline-v5.0" || mixedCandidate.Agents["omp"].Tag != "baseline-v6.0" || mixedCandidate.LarkVersion != "" {
		t.Fatalf("component versions or base capabilities were replaced: %+v", mixedCandidate)
	}
	if rec := doBodyReq(t, s.Handler(), "PUT", "/v1/resident-candidate", "test-token", `{"baseTag":"baseline-v4.0","codexTag":"baseline-v4.0","ompTag":"baseline-v4.0"}`); rec.Code != http.StatusOK {
		t.Fatalf("candidate: %d %s", rec.Code, rec.Body.String())
	}
	for _, body := range []string{first, `{"tag":"baseline-v4.0","agents":{}}`, `{}`} {
		if rec := doBodyReq(t, s.Handler(), "PUT", "/v1/resident-candidate", "test-token", body); rec.Code != http.StatusBadRequest {
			t.Fatalf("obsolete or incomplete registration admitted: %d %s", rec.Code, rec.Body.String())
		}
	}
	if rec := doBodyReq(t, s.Handler(), "PUT", "/v1/resident-candidate", "test-token", `{"baseTag":"baseline-v4.0","codexTag":"baseline-v9.0","ompTag":"baseline-v4.0"}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unverified version admitted: %d %s", rec.Code, rec.Body.String())
	}
	ctx := context.Background()
	admin, err := s.accounts.Administrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ctx = accounts.WithAccess(ctx, accounts.Access{ActorID: admin.ID, OwnerID: admin.ID})
	accepted, _, err := fixtureStore(s).CreateContainerIdempotent(ctx, &controlplane.CreateEnvironmentInput{Container: environment.Container{ID: "resident", Name: "resident", Framework: "codex"}}, "create", "hash", 0)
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
	if rec := doBodyReq(t, s.Handler(), "PUT", "/v1/resident-candidate", "test-token", `{"baseTag":"baseline-v5.0","codexTag":"baseline-v5.0","ompTag":"baseline-v5.0"}`); rec.Code != http.StatusOK {
		t.Fatalf("next candidate: %d %s", rec.Code, rec.Body.String())
	}
	target, err := publishedNext.ForAgents([]string{"codex"})
	if err != nil {
		t.Fatal(err)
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
	if rec := update("", map[string]any{"revision": 0, "maintenance": false, "target": target}); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing key: %d", rec.Code)
	}
	if rec := update("op", map[string]any{"revision": 0, "maintenance": false}); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing confirmed target: %d", rec.Code)
	}
	target.Base.Tag = "baseline-v6.0"
	if rec := update("changed", map[string]any{"revision": 1, "maintenance": false, "target": target}); rec.Code != http.StatusConflict {
		t.Fatalf("stale instance revision accepted: %d", rec.Code)
	}
	target.Base.Tag = "baseline-v5.0"
	if rec := update("op", map[string]any{"revision": 0, "maintenance": false, "target": target}); rec.Code != http.StatusAccepted {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doBodyReq(t, s.Handler(), "PUT", "/v1/resident-candidate", "test-token", `{"baseTag":"baseline-v4.0","codexTag":"baseline-v4.0","ompTag":"baseline-v4.0"}`); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	target.Base.Tag = "baseline-v6.0"
	if rec := update("op", map[string]any{"revision": 0, "maintenance": false, "target": target}); rec.Code != http.StatusConflict {
		t.Fatalf("replay changed its target: %d", rec.Code)
	}
	target.Base.Tag = "baseline-v5.0"
	s.creator.SetResidentReleaseSource(func(context.Context, string) (environment.ResidentRelease, error) {
		return environment.ResidentRelease{}, errors.New("source offline after acceptance")
	})
	if rec := update("op", map[string]any{"revision": 0, "maintenance": false, "target": target}); rec.Code != http.StatusAccepted {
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
