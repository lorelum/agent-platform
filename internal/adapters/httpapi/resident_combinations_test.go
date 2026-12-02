package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/adapters/kubernetes/k8stest"
	"github.com/lorelum/agent-platform/internal/adapters/workerops"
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
	first := `{"base":{"repository":"ghcr.io/lorelum/agent-platform/resident-worker","tag":"baseline-v4.0"},"agents":{"codex":{"repository":"ghcr.io/lorelum/agent-platform/codex-assets","tag":"baseline-v4.0"},"omp":{"repository":"ghcr.io/lorelum/agent-platform/omp-assets","tag":"baseline-v4.0"}}}`
	next := strings.ReplaceAll(first, "baseline-v4.0", "baseline-v5.0")
	if rec := doBodyReq(t, s.Handler(), "PUT", "/v1/resident-candidate", "test-token", first); rec.Code != http.StatusOK {
		t.Fatalf("candidate: %d %s", rec.Code, rec.Body.String())
	}
	mixed := doBodyReq(t, s.Handler(), "PUT", "/v1/resident-candidate", "test-token", strings.Replace(first, "baseline-v4.0", "baseline-v5.0", 1))
	if mixed.Code != http.StatusBadRequest || decodeError(t, mixed).Error.Code != "INVALID_ARGUMENT" {
		t.Fatalf("unverified mixed publication admitted: %d %s", mixed.Code, mixed.Body.String())
	}
	if unchanged, err := fixtureStore(s).GetResidentCandidate(context.Background()); err != nil || unchanged.Base.Tag != "baseline-v4.0" {
		t.Fatalf("rejected mixture changed the complete candidate: %+v err=%v", unchanged, err)
	}
	for _, body := range []string{`{"tag":"baseline-v4.0","agents":{}}`, `{}`} {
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
	accepted, _, err := fixtureStore(s).CreateContainerIdempotent(ctx, &controlplane.CreateEnvironmentInput{Container: environment.Container{ID: "resident", Name: "resident", Framework: "codex"}, ResidentAgents: []string{"codex"}}, "create", "hash", 0)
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
	var check controlplane.ResidentUpdateCheck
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
	if rec := update("op", map[string]any{"revision": 0, "target": target}); rec.Code != http.StatusAccepted {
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

func TestBridgeResidentUpdateOnlyForEnrolledWorker(t *testing.T) {
	s := newTestServer(t, "test-token")
	store := fixtureStore(s)
	f := k8stest.NewTokenFixture(t)
	manager := workerops.NewManager(s.logger, f.Source)
	registrar := workerops.NewManagerRegistrar(manager, f.Source, "agents", "", s.logger)
	app := newHTTPTestCreator(store, f.Client, f.Client, registrar, s.cfg, s.logger)
	setHTTPTestCreator(s, app)
	const a, b = "ctr-00000000000a", "ctr-00000000000b"
	if err := app.lifecycle.SetWorkerBridge(func(id string, _ environment.ResidentCombination) (environment.BridgeWorker, error) {
		if id != a {
			return environment.BridgeWorker{}, environment.ErrInvalidSpec
		}
		return environment.BridgeWorker{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	admin, err := s.accounts.Administrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ctx = accounts.WithAccess(ctx, accounts.Access{ActorID: admin.ID, OwnerID: admin.ID})
	standalone, err := store.GetResidentCandidate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{a, b} {
		worker, _, err := store.CreateContainerIdempotent(ctx, &controlplane.CreateEnvironmentInput{
			Container:      environment.Container{ID: id, Name: id, Framework: "codex"},
			ResidentAgents: []string{"codex"},
		}, id, id, 0)
		if err != nil {
			t.Fatal(err)
		}
		var refs environment.K8sRefs
		if err := json.Unmarshal([]byte(worker.K8sRefsJSON), &refs); err != nil {
			t.Fatal(err)
		}
		refs.Complete = true
		if err := store.SetK8sRefs(ctx, id, refs); err != nil {
			t.Fatal(err)
		}
		if err := store.SetContainerStatus(ctx, id, "running"); err != nil {
			t.Fatal(err)
		}
	}
	bridge := standalone
	bridge.Base = environment.ResidentImage{
		Repository: "ghcr.io/lorelum/agent-platform/resident-bridge-candidate",
		Tag:        "sha256:" + strings.Repeat("a", 64),
	}
	app.SetBridgeCandidate(func(id string) *environment.ResidentCombination {
		if id == a {
			return &bridge
		}
		return nil
	})
	check := func(id string) controlplane.ResidentUpdateCheck {
		t.Helper()
		rec := doReq(t, s.Handler(), "GET", "/v1/containers/"+id+"/runtime-update-check", "test-token")
		var result controlplane.ResidentUpdateCheck
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
			t.Fatalf("check %s: %d %s", id, rec.Code, rec.Body.String())
		}
		return result
	}
	update := func(id, key string, revision int64, target environment.ResidentCombination, status int) {
		t.Helper()
		data, err := json.Marshal(map[string]any{"revision": revision, "target": target})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "/v1/containers/"+id+"/runtime-update", bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("update %s: %d, want %d: %s", id, rec.Code, status, rec.Body.String())
		}
	}
	eligible, other := check(a), check(b)
	if eligible.Status != "available" || eligible.Target.Base != bridge.Base || len(eligible.Target.Agents) != 1 ||
		other.Status != "no_update" || other.Target.Base != standalone.Base {
		t.Fatalf("candidate selection: A %+v, B %+v", eligible, other)
	}
	unapproved := eligible.Target
	unapproved.Base.Tag = "sha256:" + strings.Repeat("b", 64)
	update(a, "different-digest", eligible.Revision, unapproved, http.StatusConflict)
	update(b, "bridge", other.Revision, eligible.Target, http.StatusConflict)
	update(a, "bridge", eligible.Revision, eligible.Target, http.StatusAccepted)
	app.SetBridgeCandidate(nil)
	update(a, "bridge", eligible.Revision, eligible.Target, http.StatusAccepted)
	for id, want := range map[string]struct {
		base     environment.ResidentImage
		revision int64
	}{a: {bridge.Base, 1}, b: {standalone.Base, 0}} {
		worker, err := store.GetContainer(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		var refs environment.K8sRefs
		if json.Unmarshal([]byte(worker.K8sRefsJSON), &refs) != nil || refs.Combination == nil ||
			refs.Combination.Base != want.base || worker.DesiredRevision != want.revision {
			t.Fatalf("persisted target %s: %+v, revision %d", id, refs.Combination, worker.DesiredRevision)
		}
	}
	update(a, "rollback", 1, other.Target, http.StatusAccepted)
}
