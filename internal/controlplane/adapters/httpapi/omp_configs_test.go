package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane/config"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/native/omp"
	"github.com/lorelum/agent-platform/internal/controlplane/support/audit"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
)

type httpOMPSecrets struct {
	mu       sync.Mutex
	profiles map[string]map[string]string
	instance map[string][]byte
}

func newHTTPOMPSecrets() *httpOMPSecrets {
	return &httpOMPSecrets{profiles: map[string]map[string]string{}, instance: map[string][]byte{}}
}

func (f *httpOMPSecrets) GetProfileSecrets(_ context.Context, id string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]string{}
	for k, v := range f.profiles[id] {
		out[k] = v
	}
	return out, nil
}

func (f *httpOMPSecrets) PutProfileSecrets(_ context.Context, id string, values map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(values) == 0 {
		delete(f.profiles, id)
		return nil
	}
	out := map[string]string{}
	for k, v := range values {
		out[k] = v
	}
	f.profiles[id] = out
	return nil
}

func (f *httpOMPSecrets) DeleteProfileSecrets(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.profiles, id)
	return nil
}

func (f *httpOMPSecrets) EnsureInstanceModels(_ context.Context, id string, data []byte) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.instance[id]; ok {
		return false, nil
	}
	f.instance[id] = append([]byte(nil), data...)
	return true, nil
}

func (f *httpOMPSecrets) WriteInstanceModels(_ context.Context, id string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.instance[id] = append([]byte(nil), data...)
	return nil
}

func (f *httpOMPSecrets) ReadInstanceModels(_ context.Context, id string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.instance[id]
	if !ok {
		return nil, omp.ErrSecretMissing
	}
	return data, nil
}

func (f *httpOMPSecrets) DeleteInstanceModels(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.instance, id)
	return nil
}

func newOMPRouteServer(t *testing.T) (*Server, *sqlite.Store) {
	t.Helper()
	cfg := &config.Config{ListenAddr: ":0", DBPath: t.TempDir() + "/http-omp.db", LogLevel: "info", APIToken: "test-token", K8sNamespace: "agents", MaxContainers: 10}
	store, err := openHTTPFixtureCopy(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := newServer(cfg, store, logger, nil, nil)
	server.omp = agentconfig.New(store, newHTTPOMPSecrets())
	return server, store
}

const httpOMPModels = `providers:
  main:
    baseUrl: https://api.example.test/v1
    apiKey: synthetic-http-credential
`

func createHTTPOMPProfile(t *testing.T, s *Server) string {
	t.Helper()
	body := `{"id":"omp-http","name":"http","configYAML":"a: 1\n","modelsYAML":` + quoteJSON(httpOMPModels) + `}`
	rec := doBodyReq(t, s.Handler(), http.MethodPost, "/v1/omp-configs", "test-token", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create=%d %s", rec.Code, rec.Body.String())
	}
	var profile ompConfigView
	if err := json.Unmarshal(rec.Body.Bytes(), &profile); err != nil || profile.ID != "omp-http" || profile.Version != 1 {
		t.Fatalf("profile=%+v err=%v", profile, err)
	}
	if strings.Contains(profile.ModelsYAML, "synthetic-http-credential") || !strings.Contains(profile.ModelsYAML, omp.RedactionSentinel) {
		t.Fatalf("create response leaked: %s", profile.ModelsYAML)
	}
	return profile.ID
}

func quoteJSON(value string) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func TestOMPConfigRoutesRedactAndRevealExplicitly(t *testing.T) {
	s, _ := newOMPRouteServer(t)
	id := createHTTPOMPProfile(t, s)
	rec := doReq(t, s.Handler(), http.MethodGet, "/v1/omp-configs", "test-token")
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("list=%d", rec.Code)
	}
	var list ompConfigListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Items) != 1 || strings.Contains(list.Items[0].ModelsYAML, "synthetic-http-credential") {
		t.Fatalf("list=%+v err=%v", list, err)
	}
	rec = doReq(t, s.Handler(), http.MethodGet, "/v1/omp-configs/"+id, "test-token")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "synthetic-http-credential") || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("normal get=%d headers=%v body=%s", rec.Code, rec.Header(), rec.Body.String())
	}
	rec = doReq(t, s.Handler(), http.MethodGet, "/v1/omp-configs/"+id+"?credentials=include", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "synthetic-http-credential") || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("include get=%d headers=%v", rec.Code, rec.Header())
	}
	rec = doReq(t, s.Handler(), http.MethodGet, "/v1/omp-configs/"+id+"?credentials=yes", "test-token")
	if rec.Code != http.StatusBadRequest || decodeError(t, rec).Error.Code != "INVALID_ARGUMENT" {
		t.Fatalf("bad query=%d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, s.Handler(), http.MethodGet, "/v1/omp-configs/"+id+"/export", "test-token")
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || strings.Contains(rec.Body.String(), "synthetic-http-credential") || !strings.Contains(rec.Header().Get("Content-Disposition"), "omp-omp-http.json") {
		t.Fatalf("masked export=%d headers=%v", rec.Code, rec.Header())
	}
	rec = doReq(t, s.Handler(), http.MethodGet, "/v1/omp-configs/"+id+"/export?credentials=include", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "synthetic-http-credential") || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("explicit export=%d headers=%v", rec.Code, rec.Header())
	}
}

func TestOMPConfigUpdatePreservesSentinelAndRejectsUnknown(t *testing.T) {
	s, _ := newOMPRouteServer(t)
	id := createHTTPOMPProfile(t, s)
	maskedBody := `{"name":"renamed","configYAML":"a: 2\n","modelsYAML":` + quoteJSON("providers:\n  main:\n    baseUrl: https://api.example.test/v1\n    apiKey: "+omp.RedactionSentinel+"\n") + `}`
	rec := doBodyReq(t, s.Handler(), http.MethodPut, "/v1/omp-configs/"+id, "test-token", maskedBody)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "synthetic-http-credential") {
		t.Fatalf("update=%d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, s.Handler(), http.MethodGet, "/v1/omp-configs/"+id+"?credentials=include", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "synthetic-http-credential") {
		t.Fatalf("preserved credential lost: %d %s", rec.Code, rec.Body.String())
	}
	unknown := `{"name":"x","configYAML":"a: 1\n","modelsYAML":` + quoteJSON("providers:\n  main:\n    apiKey: "+omp.RedactionSentinel+"\n") + `}`
	rec = doBodyReq(t, s.Handler(), http.MethodPut, "/v1/omp-configs/missing", "test-token", unknown)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing profile=%d %s", rec.Code, rec.Body.String())
	}
	rec = doBodyReq(t, s.Handler(), http.MethodPost, "/v1/omp-configs", "test-token", unknown)
	if rec.Code != http.StatusUnprocessableEntity || decodeError(t, rec).Error.Code != "CONFIG_INVALID" {
		t.Fatalf("unknown sentinel=%d %s", rec.Code, rec.Body.String())
	}
}

func TestOMPApplyGuards(t *testing.T) {
	s, store := newOMPRouteServer(t)
	if err := registerHTTPFixtureContainer(store, context.Background(), &environment.Container{ID: "available", Name: "unavailable-orchestration", Framework: "codex", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	profileID := createHTTPOMPProfile(t, s)
	s.agentconfig = nil
	if rec := doBodyReq(t, s.Handler(), http.MethodPost, "/v1/containers/available/omp-config", "test-token", `{}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("apply without orchestration=%d", rec.Code)
	}
	bad := doReq(t, s.Handler(), http.MethodGet, "/v1/containers/missing/omp-config", "test-token")
	if bad.Code != http.StatusNotFound {
		t.Fatalf("status missing=%d %s", bad.Code, bad.Body.String())
	}
	if rec := doReq(t, s.Handler(), http.MethodPost, "/v1/omp-configs/"+profileID+"/export", "test-token"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("method=%d", rec.Code)
	}
	s.catalog = nil
	if rec := doReq(t, s.Handler(), http.MethodGet, "/v1/containers/available/omp-config", "test-token"); rec.Code != http.StatusServiceUnavailable || decodeError(t, rec).Error.Code != "INTERNAL" {
		t.Fatalf("status without catalog=%d %s", rec.Code, rec.Body.String())
	}
}

func TestOMPStatusAggregatesAuditEvidence(t *testing.T) {
	s, store := newOMPRouteServer(t)
	ctx := context.Background()
	if err := registerHTTPFixtureContainer(store, ctx, &environment.Container{ID: "ctr-status", Name: "status", Framework: "codex", Status: "running", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	rec := doReq(t, s.Handler(), http.MethodGet, "/v1/containers/ctr-status/omp-config", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"none"`) {
		t.Fatalf("none=%d %s", rec.Code, rec.Body.String())
	}
	appendOMPAudit(t, store, "audit-accepted", "container.omp.accepted", map[string]any{"ompConfigId": "omp-x", "version": 1})
	rec = doReq(t, s.Handler(), http.MethodGet, "/v1/containers/ctr-status/omp-config", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"applying"`) || !strings.Contains(rec.Body.String(), "omp-x") {
		t.Fatalf("accepted=%d %s", rec.Code, rec.Body.String())
	}
	activation := &omp.Activation{
		ConfigSHA256: strings.Repeat("a", 64), ModelsSHA256: strings.Repeat("b", 64),
		File: omp.StageOutcome{Status: "succeeded"}, Discovery: omp.StageOutcome{Status: "succeeded"},
		Directories: []omp.DirectoryOutcome{{CWD: "/workspace", StageOutcome: omp.StageOutcome{Status: "succeeded"}}},
		Sessions:    []omp.SessionOutcome{{AgentID: "a", CWD: "/workspace", StageOutcome: omp.StageOutcome{Status: "failed", Reason: "no rollout"}}},
	}
	appendOMPAudit(t, store, "audit-activated", "container.omp.activated", map[string]any{"ompConfigId": "omp-x", "version": 1, "result": activation})
	rec = doReq(t, s.Handler(), http.MethodGet, "/v1/containers/ctr-status/omp-config", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"partial"`) || !strings.Contains(rec.Body.String(), "no rollout") {
		t.Fatalf("partial=%d %s", rec.Code, rec.Body.String())
	}
	appendOMPAudit(t, store, "audit-failed", "container.omp.failed", map[string]any{"ompConfigId": "omp-x", "version": 2, "err": "not confirmed", "unknown": true})
	rec = doReq(t, s.Handler(), http.MethodGet, "/v1/containers/ctr-status/omp-config", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"unknown"`) || !strings.Contains(rec.Body.String(), "not confirmed") {
		t.Fatalf("unknown=%d %s", rec.Code, rec.Body.String())
	}
}

func TestOMPStatusOperationIDIsStrict(t *testing.T) {
	s, store := newOMPRouteServer(t)
	ctx := context.Background()
	if err := registerHTTPFixtureContainer(store, ctx, &environment.Container{ID: "ctr-status", Name: "status", Framework: "codex", Status: "running", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	appendOMPAudit(t, store, "op-a-accepted", "container.omp.accepted", map[string]any{"ompConfigId": "omp-x", "version": 1, "operationId": "op-a"})
	appendOMPAudit(t, store, "op-b-accepted", "container.omp.accepted", map[string]any{"ompConfigId": "omp-y", "version": 2, "operationId": "op-b"})
	activation := &omp.Activation{
		ConfigSHA256: strings.Repeat("a", 64), ModelsSHA256: strings.Repeat("b", 64),
		File: omp.StageOutcome{Status: "succeeded"}, Discovery: omp.StageOutcome{Status: "succeeded"},
		Directories: []omp.DirectoryOutcome{{CWD: "/workspace", StageOutcome: omp.StageOutcome{Status: "succeeded"}}},
	}
	appendOMPAudit(t, store, "op-b-activated", "container.omp.activated", map[string]any{"ompConfigId": "omp-y", "version": 2, "operationId": "op-b", "result": activation})

	rec := doReq(t, s.Handler(), http.MethodGet, "/v1/containers/ctr-status/omp-config?operationId=op-a", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"applying"`) || strings.Contains(rec.Body.String(), "omp-y") {
		t.Fatalf("op-a must not borrow op-b: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, s.Handler(), http.MethodGet, "/v1/containers/ctr-status/omp-config?operationId=op-b", "test-token")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"activated"`) || !strings.Contains(rec.Body.String(), `"operationId":"op-b"`) {
		t.Fatalf("op-b=%d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, s.Handler(), http.MethodGet, "/v1/containers/ctr-status/omp-config?operationId=missing", "test-token"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown operation = %d %s", rec.Code, rec.Body.String())
	}
}

func appendOMPAudit(t *testing.T, store *sqlite.Store, id, action string, detail map[string]any) {
	t.Helper()
	raw, err := json.Marshal(detail)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AppendAuditLog(context.Background(), &audit.AuditLog{ID: id, Who: "admin", Action: action, Target: "container:ctr-status", DetailJSON: string(raw)}); err != nil {
		t.Fatal(err)
	}
}

func TestInterruptedOMPApplicationEventuallyReportsUnknown(t *testing.T) {
	s, store := newOMPRouteServer(t)
	ctx := context.Background()
	if err := registerHTTPFixtureContainer(store, ctx, &environment.Container{ID: "ctr-status", Name: "interrupted", Framework: "codex", Status: "running", ConfigJSON: "{}"}); err != nil {
		t.Fatal(err)
	}
	// Persist acceptance with no completion, as after CP termination or lost audit.
	db, err := sql.Open("sqlite", s.cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `INSERT INTO audit_logs(id,who,action,target,detail_json,created_at) VALUES(?,?,?,?,?,datetime('now','-6 minutes'))`, "interrupted", "admin", "container.omp.accepted", "container:ctr-status", `{"ompConfigId":"omp-x","version":1}`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO audit_logs(id,who,action,target,detail_json,created_at) VALUES(?,?,?,?,?,datetime('now','-6 minutes'))`, "interrupted-codex", "admin", "container.catalog.accepted", "container:ctr-status", `{"profile":"catalog-x"}`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sqlite.Open(ctx, s.cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	restarted := newServer(s.cfg, reopened, s.logger, nil, nil)
	for _, endpoint := range []string{"omp-config", "catalog-profile"} {
		rec := doReq(t, restarted.Handler(), http.MethodGet, "/v1/containers/ctr-status/"+endpoint, "test-token")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"unknown"`) {
			t.Fatalf("interrupted application still presented as active: %d %s", rec.Code, rec.Body.String())
		}
	}
	latest, found, err := reopened.LatestOMPActivation(ctx, "ctr-status")
	if err != nil || !found || latest.Action != "container.omp.accepted" {
		t.Fatal("status read mutated or replayed the interrupted operation")
	}
}
