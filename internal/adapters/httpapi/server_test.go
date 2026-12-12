package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/adapters/gatewayclient"
	k8s "github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/adapters/workerops"
	"github.com/lorelum/agent-platform/internal/agentrun"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"github.com/lorelum/agent-platform/internal/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/assembly/plugins"
	"github.com/lorelum/agent-platform/internal/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	taskenv "github.com/lorelum/agent-platform/internal/execution/environment"
	execservice "github.com/lorelum/agent-platform/internal/execution/service"
	config "github.com/lorelum/agent-platform/internal/settings"
	_ "modernc.org/sqlite"
)

type testErrorEnvelope struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Status  int    `json:"status"`
		TraceID string `json:"traceId"`
	} `json:"error"`
}

// openHTTPFixtureStore seeds only HTTP test fixtures; production DB migrations do not seed an image.
func openHTTPFixtureStore(ctx context.Context, path string) (*sqlite.Store, error) {
	store, err := sqlite.Open(ctx, path)
	if err != nil {
		return nil, err
	}
	if err := store.SetResidentCandidate(ctx, environment.ResidentCombination{
		Base:        environment.ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: "baseline-v2.15"},
		Agents:      map[string]environment.ResidentImage{"codex": {Repository: "ghcr.io/example/codex-assets", Tag: "baseline-v2.15"}},
		GHVersion:   "2.97.0",
		LarkVersion: "1.0.99",
	}); err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}

// Cache only closed database bytes; every server gets its own writable copy.
var httpFixtureDatabase = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "agent-platform-http-fixture-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "test.db")
	ctx := context.Background()
	store, err := openHTTPFixtureStore(ctx, path)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	service, err := accounts.New(store)
	if err != nil {
		return nil, err
	}
	if _, err := service.Initialize(ctx, "operator", fixturePassword); err != nil {
		return nil, err
	}
	// Closing the final connection checkpoints WAL before reading the main file.
	if err := store.Close(); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
})

func openHTTPFixtureCopy(ctx context.Context, path string) (*sqlite.Store, error) {
	data, err := httpFixtureDatabase()
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if writeErr != nil {
		return nil, writeErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return sqlite.Open(ctx, path)
}

func newTestServer(t *testing.T, apiToken string) *Server {
	t.Helper()
	cfg := &config.Config{
		ListenAddr: ":0",
		DBPath:     filepath.Join(t.TempDir(), "test.db"),
		LogLevel:   "info",
		APIToken:   apiToken,
	}
	store, err := openHTTPFixtureCopy(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return newServer(cfg, store, logger, nil, nil)
}

func TestHTTPFixturesIsolateWrites(t *testing.T) {
	// Reusing the same unique resource in separate tests must not conflict,
	// including after the first test's database has been closed and removed.
	for _, name := range []string{"first", "after cleanup"} {
		t.Run(name, func(t *testing.T) {
			server := newTestServer(t, "test-token")
			before := doReq(t, server.Handler(), http.MethodGet, "/v1/framework-images/pi", "test-token")
			if before.Code != http.StatusNotFound {
				t.Fatalf("another fixture's resource is visible: %d %s", before.Code, before.Body.String())
			}
			created := doBodyReq(t, server.Handler(), http.MethodPost, "/v1/framework-images", "test-token", `{"framework":"pi","repository":"ghcr.io/example/pi-worker","tag":"baseline-v2.15"}`)
			if created.Code != http.StatusCreated {
				t.Fatalf("independent creation failed: %d %s", created.Code, created.Body.String())
			}
			after := doReq(t, server.Handler(), http.MethodGet, "/v1/framework-images/pi", "test-token")
			if after.Code != http.StatusOK {
				t.Fatalf("fixture write not retained: %d %s", after.Code, after.Body.String())
			}
		})
	}
}

func doReq(t *testing.T, h http.Handler, method, path, token string) *httptest.ResponseRecorder {
	return doBodyReq(t, h, method, path, token, "")
}

func doBodyReq(t *testing.T, h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeError(t *testing.T, rec *httptest.ResponseRecorder) testErrorEnvelope {
	t.Helper()
	var body testErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v; body=%s", err, rec.Body.String())
	}
	assertAPIErrorContract(t, rec, body)
	return body
}

type fakeLogReader struct {
	deployment string
	framework  string
	opts       k8s.LogOptions
	body       string
	err        error
}

func (f *fakeLogReader) ReadContainerLogs(_ context.Context, deployment, framework string, opts k8s.LogOptions) (io.ReadCloser, error) {
	f.deployment, f.framework, f.opts = deployment, framework, opts
	if f.err != nil {
		return nil, f.err
	}
	return io.NopCloser(strings.NewReader(f.body)), nil
}

// Retired policy clients must not silently re-enable automatic release.
func TestIdlePolicyRoutesRetired(t *testing.T) {
	s := newTestServer(t, "test-token")
	if err := createHTTPFixtureContainer(fixtureStore(s), context.Background(), &environment.Container{ID: "c-idle", Name: "idle", Framework: "codex"}); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"GET", "POST"} {
		rec := doBodyReq(t, s.Handler(), method, "/v1/containers/c-idle/idle-policy", "test-token", `{"exempt":false,"idleForMinutes":1}`)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s retired policy: %d %s", method, rec.Code, rec.Body.String())
		}
	}
}

func TestCatalogProfileRoutes(t *testing.T) {
	s := newTestServer(t, "test-token")
	// data 语义已定型（#111）：codex profile = {"entries":[四字段条目]}
	create := doBodyReq(t, s.Handler(), "POST", "/v1/catalog/profiles", "test-token", `{"id":"codex-default","framework":"codex","name":"default","data":{"entries":[{"displayName":"GPT-5","model":"gpt-5","contextWindow":400000,"reasoningLevels":["low","medium","high"]}]}}`)
	if create.Code != http.StatusCreated {
		t.Fatalf("create profile=%d body=%s", create.Code, create.Body.String())
	}
	if strings.Contains(create.Body.String(), "data_json") {
		t.Fatal("HTTP profile must not expose data_json")
	}
	// 坏 data（codex 但不可渲染为 entries）在写路径拒绝（渲染级校验前移）
	bad := doBodyReq(t, s.Handler(), "POST", "/v1/catalog/profiles", "test-token", `{"id":"bad","framework":"codex","name":"bad","data":{"model":"gpt-5"}}`)
	if bad.Code != http.StatusUnprocessableEntity || decodeError(t, bad).Error.Code != "CONFIG_INVALID" {
		t.Fatalf("bad profile=%d body=%s", bad.Code, bad.Body.String())
	}
	// review #112 F1：零值字段条目——Parse 放行、全深度 Render 校验才拦
	zero := doBodyReq(t, s.Handler(), "POST", "/v1/catalog/profiles", "test-token", `{"id":"zero","framework":"codex","name":"zero","data":{"entries":[{"displayName":"","model":"","contextWindow":0,"reasoningLevels":[]}]}}`)
	if zero.Code != http.StatusUnprocessableEntity || decodeError(t, zero).Error.Code != "CONFIG_INVALID" {
		t.Fatalf("zero-field profile=%d body=%s", zero.Code, zero.Body.String())
	}
	duplicate := doBodyReq(t, s.Handler(), "POST", "/v1/catalog/profiles", "test-token", `{"id":"other","framework":"codex","name":"default","data":{"entries":[{"displayName":"A","model":"m-a","contextWindow":1,"reasoningLevels":["low"]}]}}`)
	if duplicate.Code != http.StatusConflict || decodeError(t, duplicate).Error.Code != "CONFLICT" {
		t.Fatalf("duplicate profile=%d body=%s", duplicate.Code, duplicate.Body.String())
	}
	update := doBodyReq(t, s.Handler(), "PUT", "/v1/catalog/profiles/codex-default", "test-token", `{"framework":"codex","name":"renamed","data":{"entries":[{"displayName":"GPT-5.6","model":"gpt-5.6-luna","contextWindow":400000,"reasoningLevels":["low","medium","high"]}]}}`)
	if update.Code != http.StatusOK || !strings.Contains(update.Body.String(), "gpt-5.6-luna") {
		t.Fatalf("update profile=%d body=%s", update.Code, update.Body.String())
	}
	list := doReq(t, s.Handler(), "GET", "/v1/catalog/profiles", "test-token")
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), "codex-default") {
		t.Fatalf("list profile=%d body=%s", list.Code, list.Body.String())
	}
	get := doReq(t, s.Handler(), "GET", "/v1/catalog/profiles/codex-default", "test-token")
	if get.Code != http.StatusOK {
		t.Fatalf("get profile=%d body=%s", get.Code, get.Body.String())
	}
	deleteRec := doReq(t, s.Handler(), "DELETE", "/v1/catalog/profiles/codex-default", "test-token")
	if deleteRec.Code != http.StatusNoContent {
		t.Fatalf("delete profile=%d body=%s", deleteRec.Code, deleteRec.Body.String())
	}
}

func TestContainerLogsRoute(t *testing.T) {
	s := newTestServer(t, "test-token")
	if err := createHTTPFixtureContainer(fixtureStore(s), context.Background(), &environment.Container{ID: "c-logs", Name: "logs", Framework: "codex", K8sRefsJSON: `{"deployment":"worker-1"}`}); err != nil {
		t.Fatal(err)
	}
	fake := &fakeLogReader{body: "first\nsecond\n"}
	s.logReader = fake
	rec := doReq(t, s.Handler(), "GET", "/v1/containers/c-logs/logs?tail=12&follow=true", "test-token")
	if rec.Code != http.StatusOK || rec.Body.String() != fake.body {
		t.Fatalf("logs=%d body=%q", rec.Code, rec.Body.String())
	}
	if fake.deployment != "worker-1" || fake.framework != "codex" || fake.opts != (k8s.LogOptions{TailLines: 12, Follow: true}) {
		t.Fatalf("reader args deployment=%q framework=%q opts=%+v", fake.deployment, fake.framework, fake.opts)
	}
	for _, query := range []string{"?tail=0", "?tail=10001", "?follow=maybe"} {
		bad := doReq(t, s.Handler(), "GET", "/v1/containers/c-logs/logs"+query, "test-token")
		if bad.Code != http.StatusBadRequest {
			t.Fatalf("invalid logs query %s status=%d", query, bad.Code)
		}
	}
	missing := doReq(t, s.Handler(), "GET", "/v1/containers/no/logs", "test-token")
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing container logs=%d", missing.Code)
	}
}

func TestContainerLogsErrorMapping(t *testing.T) {
	cases := []struct {
		name       string
		readerErr  error
		wantStatus int
	}{
		{name: "reader unavailable", wantStatus: http.StatusServiceUnavailable},
		{name: "no ready pod", readerErr: k8s.ErrNoReadyPod, wantStatus: http.StatusServiceUnavailable},
		{name: "unsupported framework", readerErr: k8s.ErrUnsupportedFramework, wantStatus: http.StatusServiceUnavailable},
		{name: "request timeout", readerErr: k8s.ErrRequestTimeout, wantStatus: http.StatusGatewayTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t, "test-token")
			if err := createHTTPFixtureContainer(fixtureStore(s), context.Background(), &environment.Container{ID: "c-logs-error", Name: "logs-error", Framework: "codex", K8sRefsJSON: `{"deployment":"worker-1"}`}); err != nil {
				t.Fatal(err)
			}
			if tc.readerErr != nil {
				s.logReader = &fakeLogReader{err: tc.readerErr}
			}
			rec := doReq(t, s.Handler(), "GET", "/v1/containers/c-logs-error/logs", "test-token")
			if rec.Code != tc.wantStatus {
				t.Fatalf("status=%d want=%d body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			got := decodeError(t, rec)
			if got.Error.Code != "INTERNAL" {
				t.Fatalf("error code=%q want INTERNAL", got.Error.Code)
			}
		})
	}
}

func TestHealthz(t *testing.T) {
	s := newTestServer(t, "test-token")
	rec := doReq(t, s.Handler(), "GET", "/healthz", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz = %d, want 200", rec.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["status"] != "ok" {
		t.Errorf("healthz body = %v, want status:ok", body)
	}
}

func TestReadyz(t *testing.T) {
	s := newTestServer(t, "test-token")
	rec := doReq(t, s.Handler(), "GET", "/readyz", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("readyz = %d, want 200", rec.Code)
	}
}

func TestManagementBearerAuth(t *testing.T) {
	s := newTestServer(t, "test-token")
	if rec := doReq(t, s.Handler(), "GET", "/v1/containers", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("无 token = %d, want 401", rec.Code)
	} else if got := decodeError(t, rec); got.Error.Code != "UNAUTHORIZED" {
		t.Errorf("error code=%q", got.Error.Code)
	}
	if rec := doReq(t, s.Handler(), "GET", "/v1/containers", "wrong"); rec.Code != http.StatusUnauthorized {
		t.Errorf("错 token = %d, want 401", rec.Code)
	}
}

func TestListContainersAndDetail(t *testing.T) {
	s := newTestServer(t, "test-token")
	ctx := context.Background()
	if err := registerHTTPFixtureContainer(fixtureStore(s), ctx, &environment.Container{
		ID: "c1", Name: "codex-worker-1", Framework: "codex", Status: "failed", FailureReason: environment.FailureReasonQuotaExceeded,
	}); err != nil {
		t.Fatalf("seed container: %v", err)
	}
	rec := doReq(t, s.Handler(), "GET", "/v1/containers", "test-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d, want 200", rec.Code)
	}
	var list struct {
		Items         []ContainerView `json:"items"`
		NextPageToken string          `json:"next_page_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].ID != "c1" || list.Items[0].FailureReason != environment.FailureReasonQuotaExceeded || list.NextPageToken != "" {
		t.Fatalf("list=%+v", list)
	}
	if rec := doReq(t, s.Handler(), "GET", "/v1/containers?page_size=0", "test-token"); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid page size = %d, want 400", rec.Code)
	}
	rec = doReq(t, s.Handler(), "GET", "/v1/containers/c1", "test-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("detail = %d, want 200", rec.Code)
	}
	var detail struct {
		ContainerDetailView
		ResidentJSON json.RawMessage `json:"resident"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.ID != "c1" || detail.Version != 0 || detail.FailureReason != environment.FailureReasonQuotaExceeded {
		t.Fatalf("detail=%+v", detail)
	}
	if detail.ResidentJSON != nil {
		t.Fatalf("detail with empty refs includes resident: %s", rec.Body.String())
	}
}

func TestCorruptContainerRefsRejectReadAndInjection(t *testing.T) {
	s := newTestServer(t, "test-token")
	store := fixtureStore(s)
	// A type error can leave otherwise usable fields populated after decoding.
	if err := registerHTTPFixtureContainer(store, context.Background(), &environment.Container{
		ID: "c1", Name: "corrupt-refs", Framework: "codex", Status: environment.StatusRunning,
		K8sRefsJSON: `{"deployment":"worker-1","volumeClaims":{"worker-content":"content"},"complete":"bad"}`,
	}); err != nil {
		t.Fatal(err)
	}
	s.logReader = &fakeLogReader{body: "unexpected logs"}
	s.mcp = mcp.New(store, nil, nil, controlplane.ContentFacts{Environment: s.lifecycle})
	for _, tc := range []struct {
		method, suffix, body string
		status              int
		code                string
	}{
		{http.MethodGet, "", "", http.StatusInternalServerError, "INTERNAL"},
		{http.MethodGet, "/logs", "", http.StatusServiceUnavailable, "INTERNAL"},
		{http.MethodPost, "/skills", `{"templateId":"unused"}`, http.StatusConflict, "CONFLICT"},
		{http.MethodGet, "/mcp/native", "", http.StatusConflict, "INVALID_STATE"},
	} {
		t.Run(tc.method+" /v1/containers/c1"+tc.suffix, func(t *testing.T) {
			rec := doBodyReq(t, s.Handler(), tc.method, "/v1/containers/c1"+tc.suffix, "test-token", tc.body)
			if rec.Code != tc.status || decodeError(t, rec).Error.Code != tc.code {
				t.Fatalf("status=%d body=%s, want %d %s", rec.Code, rec.Body.String(), tc.status, tc.code)
			}
		})
	}
}

func TestConfigCASRoute(t *testing.T) {
	s := newTestServer(t, "test-token")
	ctx := context.Background()
	if err := createHTTPFixtureContainer(fixtureStore(s), ctx, &environment.Container{ID: "c1", Name: "c1", Framework: "codex"}); err != nil {
		t.Fatal(err)
	}
	rec := doBodyReq(t, s.Handler(), "PUT", "/v1/containers/c1/config", "test-token", `{"config":{"modelDefault":"missing-version"}}`)
	if rec.Code != http.StatusBadRequest || decodeError(t, rec).Error.Code != "INVALID_ARGUMENT" {
		t.Fatalf("missing config version code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doBodyReq(t, s.Handler(), "PUT", "/v1/containers/c1/config", "test-token", `{"version":0,"config":{"modelDefault":"model-a"}}`)
	if rec.Code != http.StatusOK || rec.Body.String() == "" {
		t.Fatalf("first config update code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doBodyReq(t, s.Handler(), "PUT", "/v1/containers/c1/config", "test-token", `{"version":0,"config":{"modelDefault":"stale"}}`)
	if rec.Code != http.StatusConflict || decodeError(t, rec).Error.Code != "CONFLICT" {
		t.Fatalf("stale config code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doBodyReq(t, s.Handler(), "PUT", "/v1/containers/c1/config", "test-token", `{"version":1,"config":{"token":"blocked"}}`)
	if rec.Code != http.StatusUnprocessableEntity || decodeError(t, rec).Error.Code != "CONFIG_INVALID" {
		t.Fatalf("invalid config code=%d body=%s", rec.Code, rec.Body.String())
	}
	cfg, version, err := fixtureStore(s).GetDesiredConfig(ctx, "c1")
	if err != nil || version != 1 || string(cfg) != `{"modelDefault":"model-a"}` {
		t.Fatalf("stored config=%s version=%d err=%v", cfg, version, err)
	}
}

type fakeGatewayClient struct {
	readModels  []gatewayclient.UpstreamModel
	groups      []gatewayclient.UpstreamGroupView
	activeAlias string
	aliasErr    error
	config      gatewayclient.ConfigView
	gotUpdate   gatewayclient.ConfigUpdate
	gotAlias    string
	gotProtocol string
	group       gatewayclient.UpstreamGroupView
	gotRename   string
	gotDelete   string
	deleteHit   bool
	groupErr    error
	err         error
}

func (f *fakeGatewayClient) FetchUpstreamModels(_ context.Context, alias, protocol string) (gatewayclient.UpstreamModelList, error) {
	f.gotAlias = alias
	f.gotProtocol = protocol
	return gatewayclient.UpstreamModelList{Models: f.readModels}, f.err
}
func (f *fakeGatewayClient) ListUpstreams(context.Context) (gatewayclient.UpstreamsView, error) {
	view := gatewayclient.UpstreamsView{Groups: f.groups}
	if view.Groups == nil {
		view.Groups = []gatewayclient.UpstreamGroupView{}
	}
	if f.activeAlias != "" {
		alias := f.activeAlias
		view.ActiveAlias = &alias
	}
	return view, f.aliasErr
}

func (f *fakeGatewayClient) GetConfig(context.Context) (gatewayclient.ConfigView, error) {
	return f.config, f.err
}
func (f *fakeGatewayClient) GetProtocolConfig(context.Context, string) (gatewayclient.ConfigView, error) {
	return f.config, f.err
}
func (f *fakeGatewayClient) ListProtocolUpstreams(ctx context.Context, _ string) (gatewayclient.UpstreamsView, error) {
	return f.ListUpstreams(ctx)
}
func (f *fakeGatewayClient) UpdateProtocolConfig(_ context.Context, _ string, update gatewayclient.ConfigUpdate) (gatewayclient.ConfigView, error) {
	f.gotUpdate = update
	return f.config, f.err
}
func (f *fakeGatewayClient) ActivateProtocolUpstream(_ context.Context, _ string, alias string) (gatewayclient.ConfigView, error) {
	f.gotAlias = alias
	return f.config, f.err
}

func (f *fakeGatewayClient) CreateUpstreamGroup(_ context.Context, alias, baseURL, apiKey string) (gatewayclient.UpstreamGroupView, error) {
	f.gotAlias = alias
	if f.groupErr != nil {
		return gatewayclient.UpstreamGroupView{}, f.groupErr
	}
	return gatewayclient.UpstreamGroupView{Alias: alias, BaseURL: baseURL, KeyFingerprint: "sha256:aaaaaaaa…bbbb"}, nil
}
func (f *fakeGatewayClient) UpdateUpstreamGroup(_ context.Context, alias string, update gatewayclient.UpstreamGroupUpdate) (gatewayclient.UpstreamGroupView, error) {
	return f.group, f.groupErr
}
func (f *fakeGatewayClient) DeleteUpstreamGroup(_ context.Context, alias string) (bool, error) {
	f.gotAlias = alias
	f.deleteHit = true
	if f.groupErr != nil {
		return false, f.groupErr
	}
	return true, nil
}
func (f *fakeGatewayClient) RenameUpstreamGroup(_ context.Context, alias, newAlias string) (gatewayclient.UpstreamGroupView, error) {
	f.gotAlias = alias
	f.gotRename = newAlias
	if f.groupErr != nil {
		return gatewayclient.UpstreamGroupView{}, f.groupErr
	}
	return gatewayclient.UpstreamGroupView{Alias: newAlias, BaseURL: "https://relay.example", KeyFingerprint: "sha256:aaaaaaaa…bbbb"}, nil
}

func TestGatewayRoutesAndContainerConfigRead(t *testing.T) {
	cfg := &config.Config{ListenAddr: ":0", DBPath: filepath.Join(t.TempDir(), "test.db"), LogLevel: "info", APIToken: "test-token"}
	store, err := openHTTPFixtureCopy(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := createHTTPFixtureContainer(store, context.Background(), &environment.Container{ID: "c1", Name: "c1", Framework: "codex"}); err != nil {
		t.Fatal(err)
	}
	fingerprint := "sha256:12345678…abcd"
	fake := &fakeGatewayClient{
		config: gatewayclient.ConfigView{UpstreamBaseURL: "https://upstream.example.com", APIKey: gatewayclient.APIKeyView{Configured: true, Fingerprint: &fingerprint}, Generation: 3},
	}
	s := newServer(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil)), fake, nil)
	if rec := doBodyReq(t, s.Handler(), "PUT", "/v1/gateway/config", "test-token", `{}`); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("retired gateway config write: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, s.Handler(), "POST", "/v1/gateway/upstreams/corp/activate", "test-token"); rec.Code != http.StatusNotFound {
		t.Fatalf("retired gateway activation: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doBodyReq(t, s.Handler(), "POST", "/v1/containers/c1/facts", "test-token", `{}`); rec.Code != http.StatusNotFound {
		t.Fatalf("retired one-piece facts: %d %s", rec.Code, rec.Body.String())
	}

	if rec := doReq(t, s.Handler(), "GET", "/v1/gateway/config", "test-token"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), fingerprint) {
		t.Fatalf("gateway config = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, s.Handler(), "GET", "/v1/gateway/health", "test-token"); rec.Code != http.StatusNotFound {
		t.Fatalf("gateway health = %d", rec.Code)
	}
	if rec := doReq(t, s.Handler(), "POST", "/v1/gateway/probe", "test-token"); rec.Code != http.StatusNotFound {
		t.Fatalf("gateway probe = %d", rec.Code)
	}

	if rec := doReq(t, s.Handler(), "GET", "/v1/gateway/models", "test-token"); rec.Code != http.StatusNotFound {
		t.Fatalf("retired model proxy = %d, want 404", rec.Code)
	}
	if rec := doBodyReq(t, s.Handler(), "PUT", "/v1/gateway/protocols/responses/config", "test-token", "{\"apiKey\":\"\"}"); rec.Code != http.StatusBadRequest || decodeError(t, rec).Error.Code != "INVALID_ARGUMENT" {
		t.Fatalf("empty gateway value = %d body=%s", rec.Code, rec.Body.String())
	}
	secret := "super-secret"
	base := "https://upstream.example.com"
	if rec := doBodyReq(t, s.Handler(), "PUT", "/v1/gateway/protocols/responses/config", "test-token", "{\"apiKey\":\"super-secret\",\"upstreamBaseURL\":\"https://upstream.example.com\"}"); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("gateway update = %d %s", rec.Code, rec.Body.String())
	}
	if fake.gotUpdate.APIKey == nil || *fake.gotUpdate.APIKey != secret || fake.gotUpdate.UpstreamBaseURL == nil || *fake.gotUpdate.UpstreamBaseURL != base {
		t.Fatalf("gateway update request = %+v", fake.gotUpdate)
	}
	if rec := doReq(t, s.Handler(), "GET", "/v1/containers/c1/config", "test-token"); rec.Code != http.StatusOK || rec.Body.String() != "{\"version\":0,\"config\":null}\n" {
		t.Fatalf("container config = %d %q", rec.Code, rec.Body.String())
	}

	// 预置上游组激活（#146 / ADR 0010）：只转发别名；非法形状在 CP 侧即 400
	// （不落到网关）；响应为脱敏配置视图，key 明文不出现在 body。
	if rec := doReq(t, s.Handler(), "POST", "/v1/gateway/protocols/responses/upstreams/corp/activate", "test-token"); rec.Code != http.StatusOK {
		t.Fatalf("activate = %d %s", rec.Code, rec.Body.String())
	}
	if fake.gotAlias != "corp" {
		t.Fatalf("别名未转发: %q", fake.gotAlias)
	}
	if rec := doReq(t, s.Handler(), "POST", "/v1/gateway/protocols/responses/upstreams/Corp/activate", "test-token"); rec.Code != http.StatusBadRequest || decodeError(t, rec).Error.Code != "INVALID_ARGUMENT" {
		t.Fatalf("非法别名 = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, s.Handler(), "GET", "/v1/gateway/protocols/responses/upstreams/corp/activate", "test-token"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("错误方法 = %d", rec.Code)
	}
}

func TestGatewayWithoutAdminTokenReturns503(t *testing.T) {
	s := newTestServer(t, "test-token")
	if rec := doReq(t, s.Handler(), "GET", "/v1/gateway/config", "test-token"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured gateway = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGatewayDependencyFailureUses502Envelope(t *testing.T) {
	cfg := &config.Config{ListenAddr: ":0", DBPath: filepath.Join(t.TempDir(), "test.db"), LogLevel: "info", APIToken: "test-token"}
	store, err := openHTTPFixtureCopy(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	fake := &fakeGatewayClient{err: &gatewayclient.Error{Status: http.StatusBadGateway, Remote: http.StatusUnauthorized, Err: errors.New("remote status 401")}}
	s := newServer(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil)), fake, nil)
	rec := doReq(t, s.Handler(), "GET", "/v1/gateway/config", "test-token")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("gateway error = %d body=%s", rec.Code, rec.Body.String())
	}
	got := decodeError(t, rec)
	if got.Error.Code != "INTERNAL" || got.Error.Status != http.StatusBadGateway {
		t.Fatalf("error=%+v", got.Error)
	}
	if strings.Contains(got.Error.Message, "401") {
		t.Fatalf("remote status leaked into message: %s", got.Error.Message)
	}
}

// TestGatewayUpstreamActivateThroughRealClient（#152）：走**真实** gatewayclient.HTTPClient
// 对接 httptest 网关，证明远端状态经客户端映射后仍保持对外语义。
// 上方 fake 直给 Error.Status 的写法曾掩盖 remoteStatus 一律塌缩 502 的缺陷——
// live 上「别名未定义」回 502 而非 openapi 声明的 404（AGENTS.md「真 fake」纪律）。
func TestGatewayUpstreamActivateThroughRealClient(t *testing.T) {
	cases := []struct {
		name      string
		remote    int
		wantCode  int
		wantError string
	}{
		{"远端 404（别名未定义）保持 404", http.StatusNotFound, http.StatusNotFound, "UPSTREAM_ALIAS_NOT_FOUND"},
		{"远端 400（预置组取值非法）保持 400", http.StatusBadRequest, http.StatusBadRequest, "INVALID_ARGUMENT"},
		{"远端 401（admin token 错）不冒泡成 401", http.StatusUnauthorized, http.StatusBadGateway, "INTERNAL"},
		{"明确拒绝", 503, 503, "GATEWAY_CONFIG_WRITE_REJECTED"},
		{"结果未知", 504, 504, "GATEWAY_CONFIG_WRITE_UNKNOWN"},
		{"发布失败", 503, 503, "GATEWAY_CONFIG_PUBLISH_FAILED"},
		{"排队超时", 504, 504, "GATEWAY_CONFIG_APPLY_TIMEOUT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/admin/protocols/responses/upstreams/corp/activate" || r.Method != http.MethodPost {
					t.Errorf("网关收到意外请求 %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tc.remote)
				if strings.HasPrefix(tc.wantError, "GATEWAY_CONFIG_") {
					fmt.Fprintf(w, `{"code":%q,"message":"sensitive remote detail"}`, strings.ToLower(strings.TrimPrefix(tc.wantError, "GATEWAY_")))
					return
				}
				_, _ = w.Write([]byte("{\"error\":{\"code\":\"upstream_alias_not_found\",\"message\":\"remote-body\"}}"))
			}))
			defer gateway.Close()

			client, err := gatewayclient.NewHTTPClient(gateway.URL, "fixture-value", gateway.Client())
			if err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{ListenAddr: ":0", DBPath: filepath.Join(t.TempDir(), "test.db"), LogLevel: "info", APIToken: "test-token"}
			store, err := openHTTPFixtureCopy(context.Background(), cfg.DBPath)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			s := newServer(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil)), client, nil)

			rec := doReq(t, s.Handler(), "POST", "/v1/gateway/protocols/responses/upstreams/corp/activate", "test-token")
			if rec.Code != tc.wantCode {
				t.Fatalf("远端 %d → 对外 %d, want %d body=%s", tc.remote, rec.Code, tc.wantCode, rec.Body.String())
			}
			if got := decodeError(t, rec); got.Error.Code != tc.wantError {
				t.Fatalf("远端 %d → code=%q, want %q", tc.remote, got.Error.Code, tc.wantError)
			}
		})
	}
}

func TestRecordAuditUsesIndependentContext(t *testing.T) {
	cfg := &config.Config{ListenAddr: ":0", DBPath: filepath.Join(t.TempDir(), "test.db"), LogLevel: "info", APIToken: "test-token"}
	store, err := openHTTPFixtureCopy(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := newServer(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	admin, err := s.accounts.Administrator(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(accounts.WithAccess(context.Background(), accounts.Access{ActorID: admin.ID, OwnerID: admin.ID}))
	cancel()
	s.recordAudit(ctx, "test.audit", "container:c1", map[string]any{"version": 1})

	db, err := sql.Open("sqlite", cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var who, target string
	if err := db.QueryRow("SELECT who,target FROM audit_logs WHERE action=?", "test.audit").Scan(&who, &target); err != nil {
		t.Fatal(err)
	}
	if who != admin.ID || target != "container:c1" {
		t.Fatalf("canceled request audit actor/target=%s/%s", who, target)
	}
	// A real business mutation and a global authenticated mutation must both
	// retain the stable operator, without a generic pre-mutation request audit.
	rec := doBodyReq(t, s.Handler(), "POST", "/v1/catalog/profiles", "test-token", `{"id":"audit-profile","framework":"codex","name":"audit","data":{"entries":[{"displayName":"Model","model":"model","contextWindow":123,"reasoningLevels":["low"]}]}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("catalog create: %d %s", rec.Code, rec.Body.String())
	}
	candidate, err := store.GetResidentCandidate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	candidate.Base.Repository = "ghcr.io/lorelum/agent-platform/resident-worker"
	candidate.Agents["codex"] = environment.ResidentImage{Repository: "ghcr.io/lorelum/agent-platform/codex-assets", Tag: candidate.Base.Tag}
	candidate.Agents["omp"] = environment.ResidentImage{Repository: "ghcr.io/lorelum/agent-platform/omp-assets", Tag: candidate.Base.Tag}
	rawCandidate, err := json.Marshal(candidate)
	if err != nil {
		t.Fatal(err)
	}
	rec = doBodyReq(t, s.Handler(), "PUT", "/v1/resident-candidate", "test-token", string(rawCandidate))
	if rec.Code != http.StatusOK {
		t.Fatalf("global candidate update: %d %s", rec.Code, rec.Body.String())
	}
	for action, wantTarget := range map[string]string{"catalog_profile.create": "catalog_profile:audit-profile", "resident_candidate.register": "resident_candidate"} {
		if err := db.QueryRow("SELECT who,target FROM audit_logs WHERE action=?", action).Scan(&who, &target); err != nil {
			t.Fatal(err)
		}
		if who != admin.ID || target != wantTarget {
			t.Fatalf("%s audit actor/target=%s/%s", action, who, target)
		}
	}
	var requests int
	if err := db.QueryRow("SELECT count(*) FROM audit_logs WHERE action='resource.request'").Scan(&requests); err != nil {
		t.Fatal(err)
	}
	if requests != 0 {
		t.Fatal("business actions also emitted generic request audits")
	}

}

type httpFakeOperator struct {
	mu             sync.Mutex
	provisionCalls int
	deleteCalls    int
	purgeCalls     int
	scaleCalls     int
	lastScaleTo    int32
	restartCalls   int
}

func (f *httpFakeOperator) Provision(_ context.Context, spec environment.WorkerSpec) (environment.ObjectRefs, error) {
	f.mu.Lock()
	f.provisionCalls++
	f.mu.Unlock()
	return k8s.DefaultRefs(spec.Namespace, spec.ContainerID), nil
}

// Resume is intentionally unsupported by this request-layer fake: wake must
// only persist acceptance and leave retained-resource behavior to lifecycle tests.
func (*httpFakeOperator) Resume(context.Context, environment.WorkerSpec, environment.ObjectRefs) (environment.ObjectRefs, error) {
	return environment.ObjectRefs{}, errors.New("HTTP wake must not resume resources synchronously")
}
func (*httpFakeOperator) Adopt(context.Context, environment.WorkerSpec) (environment.ObjectRefs, error) {
	return environment.ObjectRefs{}, nil
}
func (f *httpFakeOperator) Reconcile(ctx context.Context, spec environment.WorkerSpec) (environment.ReconcileResult, error) {
	refs, err := f.Provision(ctx, spec)
	return environment.ReconcileResult{Refs: refs}, err
}
func (*httpFakeOperator) ListManaged(context.Context) ([]environment.ObjectRefs, error) {
	return nil, nil
}
func (*httpFakeOperator) MarkOrphan(context.Context, environment.ObjectRefs) (bool, error) {
	return false, nil
}
func (f *httpFakeOperator) Scale(_ context.Context, _ environment.ObjectRefs, to int32) error {
	f.mu.Lock()
	f.scaleCalls++
	f.lastScaleTo = to
	f.mu.Unlock()
	return nil
}
func (f *httpFakeOperator) Restart(context.Context, environment.ObjectRefs) error {
	f.mu.Lock()
	f.restartCalls++
	f.mu.Unlock()
	return nil
}
func (f *httpFakeOperator) DeleteWithPVCs(context.Context, environment.ObjectRefs) error {
	f.mu.Lock()
	f.deleteCalls++
	f.purgeCalls++
	f.mu.Unlock()
	return nil
}
func (f *httpFakeOperator) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.provisionCalls, f.deleteCalls
}

func (f *httpFakeOperator) scaleStats() (int, int32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.scaleCalls, f.lastScaleTo
}

func (f *httpFakeOperator) purgeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.purgeCalls
}

type httpFakeWaiter struct{ err error }

func (f httpFakeWaiter) WaitReady(context.Context, environment.ObjectRefs) error { return f.err }

type httpFakeRegistrar struct {
	mu                             sync.Mutex
	registerCalls, unregisterCalls int
	err                            error
}

func (f *httpFakeRegistrar) Register(context.Context, string, environment.ObjectRefs) error {
	f.mu.Lock()
	f.registerCalls++
	f.mu.Unlock()
	return f.err
}
func (f *httpFakeRegistrar) Unregister(context.Context, string) error {
	f.mu.Lock()
	f.unregisterCalls++
	f.mu.Unlock()
	return f.err
}
func (f *httpFakeRegistrar) Attach(string, environment.ObjectRefs) (bool, error) { return false, nil }
func (f *httpFakeRegistrar) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.registerCalls, f.unregisterCalls
}

func newCreatorTestServer(t *testing.T, op *httpFakeOperator, reg environment.RuntimeRegistrar) (*Server, *sqlite.Store) {
	t.Helper()
	cfg := &config.Config{ListenAddr: ":0", DBPath: filepath.Join(t.TempDir(), "test.db"), LogLevel: "info", APIToken: "test-token", K8sNamespace: "agents", MaxContainers: 10}
	store, err := openHTTPFixtureCopy(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	creator := newHTTPTestCreator(store, op, httpFakeWaiter{}, reg, cfg, logger)
	server := newServer(cfg, store, logger, nil, creator)
	seedHTTPAdmission(t, server)
	return server, store
}

func TestCreateContainerRouteAndIdempotency(t *testing.T) {
	op := &httpFakeOperator{}
	reg := &httpFakeRegistrar{}
	s, store := newCreatorTestServer(t, op, reg)
	body := `{"name":"worker","framework":"codex","agents":["codex"],"config":{},"githubConfigId":"github-000000000001","larkConfigId":"lark-000000000001","catalogProfileId":"prof-creation"}`
	retired := httptest.NewRequest(http.MethodPost, "/v1/containers", strings.NewReader(strings.TrimSuffix(body, "}")+`,"mcp":[{"sourceId":"old","agents":["codex"]}]}`))
	retired.Header.Set("Authorization", "Bearer test-token")
	retired.Header.Set("Content-Type", "application/json")
	retiredRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(retiredRec, retired)
	if retiredRec.Code != http.StatusBadRequest {
		t.Fatalf("retired initial MCP field accepted: %d %s", retiredRec.Code, retiredRec.Body.String())
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/containers", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "create-1")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted || rec.Header().Get("Location") == "" {
		t.Fatalf("create=%d headers=%v body=%s", rec.Code, rec.Header(), rec.Body.String())
	}
	var result struct {
		ID     string `json:"containerId"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.ID == "" || result.Status != "creating" {
		t.Fatalf("result=%+v", result)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c, err := store.GetContainer(context.Background(), result.ID)
		if err == nil && c.Status == "running" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	current, err := store.GetContainer(context.Background(), result.ID)
	if err != nil || current.Status != "running" {
		t.Fatalf("status=%+v err=%v", current, err)
	}
	req2 := httptest.NewRequest(http.MethodPost, "/v1/containers", strings.NewReader(strings.TrimSuffix(body, "}")+`,"customEnabled":false}`))
	req2.Header.Set("Authorization", "Bearer test-token")
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Idempotency-Key", "create-1")
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req2)
	var result2 struct {
		ID string `json:"containerId"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &result2)
	if rec2.Code != http.StatusAccepted || result2.ID != result.ID {
		t.Fatalf("replay=%d body=%s", rec2.Code, rec2.Body.String())
	}
	provision, _ := op.counts()
	if provision != 1 {
		t.Fatalf("provision calls=%d", provision)
	}
	changed := httptest.NewRequest(http.MethodPost, "/v1/containers", strings.NewReader(strings.Replace(body, `,"larkConfigId":"lark-000000000001"`, "", 1)))
	changed.Header = req.Header.Clone()
	conflict := httptest.NewRecorder()
	s.Handler().ServeHTTP(conflict, changed)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("same key with a different initial Lark choice=%d body=%s", conflict.Code, conflict.Body.String())
	}
	customBody := strings.TrimSuffix(body, "}") + `,"customEnabled":true}`
	changed = httptest.NewRequest(http.MethodPost, "/v1/containers", strings.NewReader(customBody))
	changed.Header = req.Header.Clone()
	conflict = httptest.NewRecorder()
	s.Handler().ServeHTTP(conflict, changed)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("same key with a different custom runtime choice=%d body=%s", conflict.Code, conflict.Body)
	}
	if rejected := doBodyReq(t, s.Handler(), http.MethodPost, "/v1/containers", "test-token", customBody); rejected.Code != http.StatusUnprocessableEntity {
		t.Fatalf("Codex-only Worker enabled Custom: %d %s", rejected.Code, rejected.Body)
	}
	bad := doBodyReq(t, s.Handler(), http.MethodPost, "/v1/containers", "test-token", `{"name":"other","framework":"codex","agents":["pi"]}`)
	if bad.Code != http.StatusUnprocessableEntity || decodeError(t, bad).Error.Code != "CONFIG_INVALID" {
		t.Fatalf("unknown agent=%d body=%s", bad.Code, bad.Body.String())
	}
	for _, input := range []struct {
		field  string
		status int
	}{
		{`"skillTemplateId":"public-retired"`, http.StatusUnprocessableEntity},
		{`"instructions":[{"configId":"public-retired","confirmation":"confirmed"}]`, http.StatusUnprocessableEntity},
	} {
		rejected := doBodyReq(t, s.Handler(), http.MethodPost, "/v1/containers", "test-token", strings.TrimSuffix(body, "}")+","+input.field+"}")
		if rejected.Code != input.status {
			t.Fatalf("public first assembly (%s): got %d want %d: %s", input.field, rejected.Code, input.status, rejected.Body.String())
		}
	}
}

// #117 语义拆分：release = Scale 0 停算力保对象（幂等）；
// DELETE = purge 真删除（confirm 二次确认，前置 released）。
func TestReleaseRouteScalesToZeroKeepsObjects(t *testing.T) {
	ctx := context.Background()
	op := &httpFakeOperator{}
	reg := &httpFakeRegistrar{}
	s, store := newCreatorTestServer(t, op, reg)
	container := &environment.Container{ID: "ctr-release", Name: "release-worker", Framework: "codex", Status: "running"}
	if err := createHTTPFixtureContainer(store, ctx, container); err != nil {
		t.Fatal(err)
	}
	rec := doReq(t, s.Handler(), http.MethodPost, "/v1/containers/ctr-release/release", "test-token")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("release=%d body=%s", rec.Code, rec.Body.String())
	}
	got, err := store.GetContainer(ctx, container.ID)
	if err != nil || got.Status != "released" {
		t.Fatalf("container=%+v err=%v", got, err)
	}
	// 保对象：不得触发 Delete/DeleteWithPVCs
	if _, deletes := op.counts(); deletes != 0 {
		t.Fatalf("release 不得删对象（保 PVC/Secret），deleteCalls=%d", deletes)
	}
	if _, unregisters := reg.counts(); unregisters != 1 {
		t.Fatalf("release 应注销 IPC 注册，unregister=%d", unregisters)
	}
	// 幂等：重复 release 仍 202，不重复 Scale
	rec = doReq(t, s.Handler(), http.MethodPost, "/v1/containers/ctr-release/release", "test-token")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("idempotent release=%d body=%s", rec.Code, rec.Body.String())
	}
	if calls, _ := op.scaleStats(); calls != 1 {
		t.Fatalf("重复 release 不应再 Scale，calls=%d", calls)
	}
	if err := createHTTPFixtureContainer(store, ctx, &environment.Container{ID: "creating-release", Name: "creating-release", Framework: "codex", Status: "creating"}); err != nil {
		t.Fatal(err)
	}
	rec = doReq(t, s.Handler(), http.MethodPost, "/v1/containers/creating-release/release", "test-token")
	if rec.Code != http.StatusConflict || decodeError(t, rec).Error.Code != "INVALID_STATE" {
		t.Fatalf("creating release=%d body=%s", rec.Code, rec.Body.String())
	}
	if got, err := store.GetContainer(ctx, "creating-release"); err != nil || got.Status != "creating" {
		t.Fatalf("rejected release changed state=%+v err=%v", got, err)
	}
	if calls, _ := op.scaleStats(); calls != 1 {
		t.Fatalf("rejected release scaled resources: calls=%d", calls)
	}
}

func TestRestartRouteRollingRebuildGuardsStatus(t *testing.T) {
	ctx := context.Background()
	op := &httpFakeOperator{}
	reg := &httpFakeRegistrar{}
	s, store := newCreatorTestServer(t, op, reg)
	if err := createHTTPFixtureContainer(store, ctx, &environment.Container{ID: "ctr-run", Name: "run-worker", Framework: "codex", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := createHTTPFixtureContainer(store, ctx, &environment.Container{ID: "ctr-rel", Name: "rel-worker", Framework: "codex", Status: "released"}); err != nil {
		t.Fatal(err)
	}

	// running → 202，状态不变（非状态迁移），滚动重建恰一次
	rec := doReq(t, s.Handler(), http.MethodPost, "/v1/containers/ctr-run", "test-token")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("restart=%d body=%s", rec.Code, rec.Body.String())
	}
	got, err := store.GetContainer(ctx, "ctr-run")
	if err != nil || got.Status != "running" {
		t.Fatalf("restart 不得改状态：container=%+v err=%v", got, err)
	}
	op.mu.Lock()
	restarts := op.restartCalls
	op.mu.Unlock()
	if restarts != 1 {
		t.Fatalf("operator.Restart 期望恰一次，got %d", restarts)
	}

	// released → 409 INVALID_STATE（唤醒另有入口，语义不合并）
	rec = doReq(t, s.Handler(), http.MethodPost, "/v1/containers/ctr-rel", "test-token")
	if rec.Code != http.StatusConflict || decodeError(t, rec).Error.Code != "INVALID_STATE" {
		t.Fatalf("released restart=%d body=%s", rec.Code, rec.Body.String())
	}
	// 不存在 → 404
	rec = doReq(t, s.Handler(), http.MethodPost, "/v1/containers/ctr-none", "test-token")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing restart=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestPurgeRouteConfirmGateAndTombstone(t *testing.T) {
	ctx := context.Background()
	op := &httpFakeOperator{}
	reg := &httpFakeRegistrar{}
	s, store := newCreatorTestServer(t, op, reg)
	running := &environment.Container{ID: "ctr-purge", Name: "purge-worker", Framework: "codex", Status: "running"}
	if err := createHTTPFixtureContainer(store, ctx, running); err != nil {
		t.Fatal(err)
	}

	// 缺 confirm → 400 CONFIRM_REQUIRED（指引 /release，不触达 operator）
	rec := doReq(t, s.Handler(), http.MethodDelete, "/v1/containers/ctr-purge", "test-token")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("no-confirm purge=%d body=%s", rec.Code, rec.Body.String())
	}
	if code := decodeError(t, rec).Error.Code; code != "CONFIRM_REQUIRED" {
		t.Fatalf("code=%s", code)
	}
	if _, deletes := op.counts(); deletes != 0 || op.purgeCount() != 0 {
		t.Fatalf("缺 confirm 不得删任何对象")
	}

	// confirm ≠ id → 400
	rec = doReq(t, s.Handler(), http.MethodDelete, "/v1/containers/ctr-purge?confirm=other", "test-token")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("mismatched confirm purge=%d", rec.Code)
	}

	// 非 released + confirm → 409 INVALID_STATE（需先释放；契约 Error.code enum 内）
	rec = doReq(t, s.Handler(), http.MethodDelete, "/v1/containers/ctr-purge?confirm=ctr-purge", "test-token")
	if rec.Code != http.StatusConflict {
		t.Fatalf("running purge=%d body=%s", rec.Code, rec.Body.String())
	}
	if code := decodeError(t, rec).Error.Code; code != "INVALID_STATE" {
		t.Fatalf("purge 状态拒绝 code=%s, want INVALID_STATE", code)
	}
	if err := createHTTPFixtureContainer(store, ctx, &environment.Container{ID: "incomplete", Name: "incomplete", Framework: "codex", Status: "released", K8sRefsJSON: `{}`}); err != nil {
		t.Fatal(err)
	}
	rec = doReq(t, s.Handler(), http.MethodDelete, "/v1/containers/incomplete?confirm=incomplete", "test-token")
	if rec.Code != http.StatusConflict || decodeError(t, rec).Error.Code != "CONFLICT" {
		t.Fatalf("missing retained references mistaken for state rejection: %d %s", rec.Code, rec.Body.String())
	}
	if op.purgeCount() != 0 {
		t.Fatal("incomplete references reached resource deletion")
	}

	// released + confirm → 202（ADR 0013：删除后重复请求返回 404）
	if err := s.lifecycle.Release(ctx, "ctr-purge"); err != nil {
		t.Fatal(err)
	}
	rec = doReq(t, s.Handler(), http.MethodDelete, "/v1/containers/ctr-purge?confirm=ctr-purge", "test-token")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("purge=%d body=%s", rec.Code, rec.Body.String())
	}
	// 行已删除后重复 purge → 404（资源不存在）
	rec = doReq(t, s.Handler(), http.MethodDelete, "/v1/containers/ctr-purge?confirm=ctr-purge", "test-token")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("重复 purge=%d body=%s，want 404", rec.Code, rec.Body.String())
	}
}

func TestContainerDetailRuntimeSnapshot(t *testing.T) {
	ctx := context.Background()
	s := newTestServer(t, "test-token")
	if err := createHTTPFixtureContainer(fixtureStore(s), ctx, &environment.Container{ID: "c-rt", Name: "rt", Framework: "codex", Status: "running"}); err != nil {
		t.Fatal(err)
	}

	// 未装配快照提供方：省略 runtime 字段。
	rec := doReq(t, s.Handler(), "GET", "/v1/containers/c-rt", "test-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("detail = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `"activitySnapshot"`) {
		t.Fatalf("retired activity snapshot present: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"runtime"`) {
		t.Fatalf("未装配快照提供方时不应含 runtime 字段: %s", rec.Body.String())
	}

	// 装配快照提供方：返回 worker TCP 状态。
	hb := time.Unix(1700000000, 0).UTC()
	s.runtimeSnap = func(containerID string) (workerops.Snapshot, bool) {
		if containerID != "c-rt" {
			return workerops.Snapshot{State: workerops.StateUnregistered, Transport: "tcp"}, false
		}
		return workerops.Snapshot{
			State: workerops.StateHealthy, Transport: "tcp",
			RuntimeInstanceID: "ri-1", RuntimeVersion: "0.1.0", PodUID: "pod-1",
			LastHeartbeatAt: &hb, LastErrorClass: "",
		}, true
	}
	rec = doReq(t, s.Handler(), "GET", "/v1/containers/c-rt", "test-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("detail = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `"activitySnapshot"`) {
		t.Fatalf("runtime diagnostics must not restore activity snapshot: %s", rec.Body.String())
	}
	var detail struct {
		Runtime *workerops.Snapshot `json:"runtime"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Runtime == nil || detail.Runtime.State != workerops.StateHealthy ||
		detail.Runtime.RuntimeInstanceID != "ri-1" || detail.Runtime.Transport != "tcp" {
		t.Fatalf("runtime 快照不符: %+v", detail.Runtime)
	}
	if strings.Contains(rec.Body.String(), "token") {
		t.Fatalf("详情响应疑似含凭据: %s", rec.Body.String())
	}
	// 无心跳（connecting 零值快照）：lastHeartbeatAt 省略——不输出
	// 0001-01-01 伪时间（review #90 F4）
	s.runtimeSnap = func(string) (workerops.Snapshot, bool) {
		return workerops.Snapshot{State: workerops.StateConnecting, Transport: "tcp"}, true
	}
	rec = doReq(t, s.Handler(), "GET", "/v1/containers/c-rt", "test-token")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "0001-01-01") {
		t.Fatalf("零值心跳泄漏: %d %s", rec.Code, rec.Body.String())
	}
}

func TestRouteMethodsAndAllow(t *testing.T) {
	s := newTestServer(t, "test-token")
	if err := createHTTPFixtureContainer(fixtureStore(s), context.Background(), &environment.Container{ID: "c1", Name: "method-target", Framework: "codex", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		method, path string
		status       int
		allow        string
	}{
		{"GET", "/healthz", http.StatusOK, ""},
		{"POST", "/healthz", http.StatusMethodNotAllowed, "GET"},
		{"HEAD", "/healthz", http.StatusMethodNotAllowed, "GET"},
		{"PATCH", "/v1/containers", http.StatusMethodNotAllowed, "GET, POST"},
		{"POST", "/v1/containers/c1/config", http.StatusMethodNotAllowed, "GET, PUT"},
		{"PATCH", "/v1/containers/c1", http.StatusMethodNotAllowed, "DELETE, GET, POST"},
		{"GET", "/api/agents", http.StatusNotFound, ""},
		{"POST", "/v1/containers/c1/session", http.StatusNotFound, ""},
		{"GET", "/v1/containers/c1/wake", http.StatusMethodNotAllowed, "POST"},
		{"POST", "/v1/containers/c1/session/s1/message", http.StatusNotFound, ""},
	} {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			rec := doReq(t, s.Handler(), tt.method, tt.path, "test-token")
			if rec.Code != tt.status || rec.Header().Get("Allow") != tt.allow {
				t.Fatalf("status=%d Allow=%q, want %d %q", rec.Code, rec.Header().Get("Allow"), tt.status, tt.allow)
			}
			if tt.status >= 400 {
				if got := decodeError(t, rec); got.Error.Status != tt.status {
					t.Fatalf("error envelope=%+v", got.Error)
				}
			}
		})
	}
	t.Run("without creator", func(t *testing.T) {
		s.creator = nil
		for _, path := range []string{"/api/agents", "/api/sessions", "/v1/containers/c1/session/s1/message"} {
			rec := doReq(t, s.Handler(), "GET", path, "test-token")
			if rec.Code != http.StatusNotFound || decodeError(t, rec).Error.Code != "NOT_FOUND" {
				t.Errorf("GET %s: status=%d body=%s, want 404 NOT_FOUND", path, rec.Code, rec.Body.String())
			}
		}
		if rec := doReq(t, s.Handler(), "POST", "/v1/containers", "test-token"); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("create without creator = %d, want 503", rec.Code)
		}
		if rec := doReq(t, s.Handler(), "POST", "/v1/containers/c1/config", "test-token"); rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("config wrong method = %d, want 405", rec.Code)
		} else if got := decodeError(t, rec); got.Error.Status != http.StatusMethodNotAllowed {
			t.Fatalf("config wrong method envelope=%+v", got.Error)
		}
	})
}

func (f *httpFakeOperator) ReconcileConfig(ctx context.Context, spec environment.WorkerSpec) (environment.ReconcileResult, error) {
	return f.Reconcile(ctx, spec)
}

func TestNewServerWiresFullDepsAndInternalDefaults(t *testing.T) {
	ctx := context.Background()
	store, err := openHTTPFixtureStore(ctx, filepath.Join(t.TempDir(), "full.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	accountService, err := accounts.New(store)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := accountService.Initialize(ctx, "operator", fixturePassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterEnvironment(ctx, &environment.Container{
		ID: "ctr-full", Name: "full-worker", Framework: "codex", Status: "running", OwnerUserID: owner.ID,
	}); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		APIToken:          "admin-token",
		ExecutionToken:    "exec-token",
		ExecutionCallerID: "caller-1",
		K8sConfigured:     false,
	}
	lifecycle := environment.NewService(store, nil, nil, nil, cfg, nil)
	ompSvc := agentconfig.New(store, nil)
	configApp := agentconfig.NewApplication(store, ompSvc, lifecycle, nil, nil)
	facts := controlplane.ContentFacts{Environment: lifecycle}
	skillsApp := skills.NewApplication(store, nil, facts, lifecycle, nil)
	instructionsApp := instructions.NewApplication(store, nil, facts, lifecycle, nil)
	githubSvc := connections.New(store, nil, nil)
	defer githubSvc.Close()
	larkSvc := connections.NewLark(store, nil, nil)
	mcpSvc := mcp.New(store, nil, nil, facts)
	pluginSvc := plugins.New(nil, facts)
	pluginSvc.ConfigureLibrary(store, nil)
	agentRuns := agentrun.New(store, nil, slog.New(slog.DiscardHandler))
	envSvc := taskenv.New(store, nil, nil, "admission", []string{"ghcr.io/allowed/"})
	files, err := execservice.OpenFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	execSvc := execservice.New(store, files, envSvc, nil)
	creator := controlplane.NewCreator(controlplane.CreatorDeps{
		Store:        store,
		Environment:  lifecycle,
		AgentConfig:  configApp,
		OMPConfig:    ompSvc,
		GitHub:       githubSvc,
		Lark:         larkSvc,
		Skills:       skillsApp,
		Instructions: instructionsApp,
		MCP:          mcpSvc,
	})

	srv := NewServer(ServerDeps{
		Config: cfg,
		Repositories: Repositories{
			Containers: store, Combinations: store, Catalog: store, TaskAssets: store,
			Skills: store, Instructions: store, Connections: store, Audit: store, Health: store,
		},
		Logger:        nil, // Verify default discard logger initializes cleanly.
		Creator:       creator,
		Lifecycle:     lifecycle,
		Accounts:      accountService,
		AgentRuns:     agentRuns,
		Skills:        skillsApp,
		SkillContent:  skills.New(store),
		Instructions:  instructionsApp,
		CodexConfig:   agentconfig.NewCodexService(store),
		AgentConfig:   configApp,
		OMPConfig:     ompSvc,
		GitHub:        githubSvc,
		Lark:          larkSvc,
		MCP:           mcpSvc,
		Plugins:       pluginSvc,
		PublicLibrary: store,
		Environments:  envSvc,
		Executions:    execSvc,
		RuntimeSnapshot: func(containerID string) (workerops.Snapshot, bool) {
			if containerID != "ctr-full" {
				return workerops.Snapshot{}, false
			}
			return workerops.Snapshot{State: workerops.StateHealthy, Transport: "tcp"}, true
		},
	})

	for _, path := range []string{
		"/healthz", "/readyz",
		"/v1/public-resources", "/v1/omp-configs", "/v1/github-configs",
		"/v1/lark-configs", "/v1/mcp-sources", "/v1/plugin-sources?agent=omp",
		"/v1/agent-runs", "/v1/users",
	} {
		if rec := doReq(t, srv.Handler(), http.MethodGet, path, "admin-token"); rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s, want 200", path, rec.Code, rec.Body.String())
		}
	}

	// RuntimeSnapshot wired through ServerDeps appears in container detail.
	if rec := doReq(t, srv.Handler(), http.MethodGet, "/v1/containers/ctr-full", "admin-token"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"state":"healthy"`) {
		t.Fatalf("GET /v1/containers/ctr-full = %d %s", rec.Code, rec.Body.String())
	}

	// Environments wired through ServerDeps parses request instead of returning 503.
	if rec := doBodyReq(t, srv.Handler(), http.MethodPut, "/v1/environments/task", "admin-token", `{invalid`); rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT /v1/environments/task = %d %s, want 400", rec.Code, rec.Body.String())
	}

	// Executions wired through ServerDeps reaches lookup (404) instead of 503 EXECUTION_UNAVAILABLE.
	if rec := doReq(t, srv.Handler(), http.MethodGet, "/v1/executions/missing-id", "exec-token"); rec.Code != http.StatusNotFound {
		t.Fatalf("GET /v1/executions/missing-id = %d %s, want 404", rec.Code, rec.Body.String())
	}

	// K8sConfigured=false keeps RESTLogReader unconfigured (503).
	if rec := doReq(t, srv.Handler(), http.MethodGet, "/v1/containers/ctr-full/logs", "admin-token"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /v1/containers/ctr-full/logs = %d %s, want 503", rec.Code, rec.Body.String())
	}
}
