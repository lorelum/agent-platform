package http

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/config"
	"github.com/lorelum/agent-platform/internal/gatewayclient"
	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/lifecycle"
	"github.com/lorelum/agent-platform/internal/runtime"
	"github.com/lorelum/agent-platform/internal/session"
	"github.com/lorelum/agent-platform/internal/storage"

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

type testRuntime struct{}

func (testRuntime) Call(context.Context, string, any) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}

func (testRuntime) On(string, runtime.EventHandler) {}

// newServerWithGatewayFake 注入 Gateway client 的测试构造（原生产构造器
// NewServerWithGateway 仅测试使用，已归位测试侧）。
func newServerWithGatewayFake(cfg *config.Config, store *storage.Store, sessMgr *session.Manager, logger *slog.Logger, gw gatewayclient.Client) *Server {
	return newServer(cfg, store, sessMgr, logger, gw, nil)
}

func newTestServer(t *testing.T, apiToken string) *Server {
	t.Helper()
	cfg := &config.Config{
		ListenAddr: ":0",
		DBPath:     filepath.Join(t.TempDir(), "test.db"),
		LogLevel:   "info",
		APIToken:   apiToken,
	}
	store, err := storage.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return newServer(cfg, store, nil, logger, nil, nil)
}

func newSessionTestServer(t *testing.T, apiToken string) *Server {
	t.Helper()
	cfg := &config.Config{
		ListenAddr: ":0",
		DBPath:     filepath.Join(t.TempDir(), "test.db"),
		LogLevel:   "info",
		APIToken:   apiToken,
	}
	store, err := storage.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := session.NewManager(testRuntime{}, store, logger)
	return newServer(cfg, store, mgr, logger, nil, nil)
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
	if body.Error.TraceID == "" || body.Error.Status != rec.Code {
		t.Fatalf("error envelope=%+v status=%d", body, rec.Code)
	}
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

func TestIdlePolicyRoutes(t *testing.T) {
	s := newTestServer(t, "test-token")
	if err := s.store.CreateContainer(context.Background(), &storage.Container{ID: "c-idle", Name: "idle", Framework: "codex", ConfigJSON: `{"model":"m"}`}); err != nil {
		t.Fatal(err)
	}
	get := doReq(t, s.Handler(), "GET", "/v1/containers/c-idle/idle-policy", "test-token")
	if get.Code != http.StatusOK {
		t.Fatalf("default idle policy=%d body=%s", get.Code, get.Body.String())
	}
	var defaultPolicy storage.IdlePolicy
	if err := json.Unmarshal(get.Body.Bytes(), &defaultPolicy); err != nil || defaultPolicy != (storage.IdlePolicy{IdleForMinutes: 30}) {
		t.Fatalf("default policy=%+v err=%v", defaultPolicy, err)
	}
	post := doBodyReq(t, s.Handler(), "POST", "/v1/containers/c-idle/idle-policy", "test-token", `{"exempt":true,"idleForMinutes":45}`)
	if post.Code != http.StatusOK {
		t.Fatalf("set idle policy=%d body=%s", post.Code, post.Body.String())
	}
	bad := doBodyReq(t, s.Handler(), "POST", "/v1/containers/c-idle/idle-policy", "test-token", `{"exempt":false,"idleForMinutes":0}`)
	if bad.Code != http.StatusUnprocessableEntity || decodeError(t, bad).Error.Code != "CONFIG_INVALID" {
		t.Fatalf("invalid idle policy=%d body=%s", bad.Code, bad.Body.String())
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
	if err := s.store.CreateContainer(context.Background(), &storage.Container{ID: "c-logs", Name: "logs", Framework: "codex", K8sRefsJSON: `{"deployment":"worker-1"}`}); err != nil {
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
			if err := s.store.CreateContainer(context.Background(), &storage.Container{ID: "c-logs-error", Name: "logs-error", Framework: "codex", K8sRefsJSON: `{"deployment":"worker-1"}`}); err != nil {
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

func TestAuthAndLogin(t *testing.T) {
	s := newTestServer(t, "test-token")
	if rec := doReq(t, s.Handler(), "GET", "/v1/containers", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("无 token = %d, want 401", rec.Code)
	} else if got := decodeError(t, rec); got.Error.Code != "UNAUTHORIZED" {
		t.Errorf("error code=%q", got.Error.Code)
	}
	if rec := doReq(t, s.Handler(), "GET", "/v1/containers", "wrong"); rec.Code != http.StatusUnauthorized {
		t.Errorf("错 token = %d, want 401", rec.Code)
	}
	if rec := doBodyReq(t, s.Handler(), "POST", "/v1/auth/login", "", `{"token":"test-token"}`); rec.Code != http.StatusNoContent {
		t.Errorf("login = %d, want 204", rec.Code)
	} else if rec.Header().Get("Cache-Control") != "no-store" || rec.Body.Len() != 0 {
		t.Errorf("login headers/body cache=%q body=%q", rec.Header().Get("Cache-Control"), rec.Body.String())
	}
	if rec := doBodyReq(t, s.Handler(), "POST", "/v1/auth/login", "", `{"token":"wrong"}`); rec.Code != http.StatusUnauthorized {
		t.Errorf("bad login = %d, want 401", rec.Code)
	}
}

func TestListContainersAndDetail(t *testing.T) {
	s := newTestServer(t, "test-token")
	ctx := context.Background()
	if err := s.store.CreateContainer(ctx, &storage.Container{
		ID: "c1", Name: "codex-worker-1", Framework: "codex", Status: "failed", FailureReason: storage.FailureReasonQuotaExceeded,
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
	if len(list.Items) != 1 || list.Items[0].ID != "c1" || list.Items[0].FailureReason != storage.FailureReasonQuotaExceeded || list.NextPageToken != "" {
		t.Fatalf("list=%+v", list)
	}
	if rec := doReq(t, s.Handler(), "GET", "/v1/containers?page_size=0", "test-token"); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid page size = %d, want 400", rec.Code)
	}
	rec = doReq(t, s.Handler(), "GET", "/v1/containers/c1", "test-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("detail = %d, want 200", rec.Code)
	}
	var detail ContainerDetailView
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.ID != "c1" || detail.Version != 0 || detail.FailureReason != storage.FailureReasonQuotaExceeded {
		t.Fatalf("detail=%+v", detail)
	}
}

func TestConfigCASRoute(t *testing.T) {
	s := newTestServer(t, "test-token")
	ctx := context.Background()
	if err := s.store.CreateContainer(ctx, &storage.Container{ID: "c1", Name: "c1", Framework: "codex"}); err != nil {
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
	cfg, version, err := s.store.GetDesiredConfig(ctx, "c1")
	if err != nil || version != 1 || string(cfg) != `{"modelDefault":"model-a"}` {
		t.Fatalf("stored config=%s version=%d err=%v", cfg, version, err)
	}
}

// 会话入口的冲突语义（live #117 修正后）：name≠id 的已登记容器放行
// （name 是用户命名字段，不是会话地址键）；framework 不符才是冲突。
func TestSessionStartConflictUsesConflictEnvelope(t *testing.T) {
	s := newSessionTestServer(t, "test-token")
	if err := s.store.CreateContainer(context.Background(), &storage.Container{
		ID: "c1", Name: "registered-name", Framework: "codex",
	}); err != nil {
		t.Fatal(err)
	}
	rec := doBodyReq(t, s.Handler(), "POST", "/v1/containers/c1/session", "test-token", `{"model":"model-a"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("name≠id 容器应可起会话 = %d body=%s", rec.Code, rec.Body.String())
	}

	if err := s.store.CreateContainer(context.Background(), &storage.Container{
		ID: "c2", Name: "pi-worker", Framework: "pi",
	}); err != nil {
		t.Fatal(err)
	}
	rec = doBodyReq(t, s.Handler(), "POST", "/v1/containers/c2/session", "test-token", `{"model":"model-a"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("framework 不符 conflict = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := decodeError(t, rec); got.Error.Code != "CONFLICT" {
		t.Fatalf("session conflict error=%+v", got.Error)
	}
}

func TestSessionRoutesAndContainerOwnership(t *testing.T) {
	s := newSessionTestServer(t, "test-token")
	rec := doBodyReq(t, s.Handler(), "POST", "/v1/containers/c1/session", "test-token", `{"model":"model-a","cwd":"/workspace","input":"hello"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create session = %d body=%s", rec.Code, rec.Body.String())
	}
	var created struct {
		SessionID string `json:"sessionId"`
		Status    string `json:"status"`
		Model     string `json:"model"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.SessionID == "" || created.Status != "running" || created.Model != "model-a" {
		t.Fatalf("created=%+v", created)
	}
	c, err := s.store.GetContainer(context.Background(), "c1")
	if err != nil || c.Framework != "codex" || c.Name != "c1" {
		t.Fatalf("implicit container=%+v err=%v", c, err)
	}
}

func TestLegacyAndUnsupportedRoutesUseErrorEnvelope(t *testing.T) {
	s := newTestServer(t, "test-token")
	for _, path := range []string{"/api/agents", "/api/sessions", "/v1/containers/c1/session/s1/message"} {
		rec := doReq(t, s.Handler(), "GET", path, "test-token")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("path %s = %d, want 404", path, rec.Code)
		}
		if got := decodeError(t, rec); got.Error.Code != "NOT_FOUND" {
			t.Fatalf("path %s error=%+v", path, got.Error)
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
}

type fakeGatewayClient struct {
	config    gatewayclient.ConfigView
	health    gatewayclient.HealthResult
	models    json.RawMessage
	gotUpdate gatewayclient.ConfigUpdate
	gotAlias  string
	group     gatewayclient.UpstreamGroupView
	gotPut    gatewayclient.UpstreamGroupPut
	gotRename string
	gotDelete string
	deleteHit bool
	groupErr  error
	err       error
}

func (f *fakeGatewayClient) GetConfig(context.Context) (gatewayclient.ConfigView, error) {
	return f.config, f.err
}
func (f *fakeGatewayClient) UpdateConfig(_ context.Context, update gatewayclient.ConfigUpdate) (gatewayclient.ConfigView, error) {
	f.gotUpdate = update
	return f.config, f.err
}
func (f *fakeGatewayClient) ActivateUpstream(_ context.Context, alias string) (gatewayclient.ConfigView, error) {
	f.gotAlias = alias
	return f.config, f.err
}

func (f *fakeGatewayClient) PutUpstreamGroup(_ context.Context, alias, baseURL, apiKey string) (gatewayclient.UpstreamGroupView, error) {
	f.gotAlias = alias
	f.gotPut = gatewayclient.UpstreamGroupPut{BaseURL: baseURL, APIKey: apiKey}
	if f.groupErr != nil {
		return gatewayclient.UpstreamGroupView{}, f.groupErr
	}
	return gatewayclient.UpstreamGroupView{Alias: alias, BaseURL: baseURL, KeyFingerprint: "sha256:aaaaaaaa…bbbb"}, nil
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

func (f *fakeGatewayClient) GetHealth(context.Context) (gatewayclient.HealthResult, error) {
	return f.health, f.err
}
func (f *fakeGatewayClient) Probe(context.Context) (gatewayclient.HealthResult, error) {
	return f.health, f.err
}
func (f *fakeGatewayClient) ListModels(context.Context) (json.RawMessage, error) {
	return f.models, f.err
}

func TestGatewayRoutesAndContainerConfigRead(t *testing.T) {
	cfg := &config.Config{ListenAddr: ":0", DBPath: filepath.Join(t.TempDir(), "test.db"), LogLevel: "info", APIToken: "test-token"}
	store, err := storage.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateContainer(context.Background(), &storage.Container{ID: "c1", Name: "c1", Framework: "codex"}); err != nil {
		t.Fatal(err)
	}
	fingerprint := "sha256:12345678…abcd"
	fake := &fakeGatewayClient{
		config: gatewayclient.ConfigView{UpstreamBaseURL: "https://upstream.example.com", APIKey: gatewayclient.APIKeyView{Configured: true, Fingerprint: &fingerprint}, Generation: 3},
		health: gatewayclient.HealthResult{View: gatewayclient.HealthView{Status: "ok", ConfigGeneration: 3}, StatusCode: http.StatusOK},
		models: json.RawMessage("{\"data\":[{\"id\":\"model-a\"}]}"),
	}
	s := newServerWithGatewayFake(cfg, store, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), fake)

	if rec := doReq(t, s.Handler(), "GET", "/v1/gateway/config", "test-token"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), fingerprint) {
		t.Fatalf("gateway config = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, s.Handler(), "GET", "/v1/gateway/health", "test-token"); rec.Code != http.StatusOK {
		t.Fatalf("gateway health = %d", rec.Code)
	}
	if rec := doReq(t, s.Handler(), "POST", "/v1/gateway/probe", "test-token"); rec.Code != http.StatusOK {
		t.Fatalf("gateway probe = %d", rec.Code)
	}
	if rec := doReq(t, s.Handler(), "GET", "/v1/gateway/models", "test-token"); rec.Code != http.StatusOK || rec.Body.String() != "{\"data\":[{\"id\":\"model-a\"}]}" {
		t.Fatalf("gateway models = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doBodyReq(t, s.Handler(), "PUT", "/v1/gateway/config", "test-token", "{\"apiKey\":\"\"}"); rec.Code != http.StatusBadRequest || decodeError(t, rec).Error.Code != "INVALID_ARGUMENT" {
		t.Fatalf("empty gateway value = %d body=%s", rec.Code, rec.Body.String())
	}
	secret := "super-secret"
	base := "https://upstream.example.com"
	if rec := doBodyReq(t, s.Handler(), "PUT", "/v1/gateway/config", "test-token", "{\"apiKey\":\"super-secret\",\"upstreamBaseURL\":\"https://upstream.example.com\"}"); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), secret) {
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
	if rec := doReq(t, s.Handler(), "POST", "/v1/gateway/upstreams/corp/activate", "test-token"); rec.Code != http.StatusOK {
		t.Fatalf("activate = %d %s", rec.Code, rec.Body.String())
	}
	if fake.gotAlias != "corp" {
		t.Fatalf("别名未转发: %q", fake.gotAlias)
	}
	if rec := doReq(t, s.Handler(), "POST", "/v1/gateway/upstreams/Corp/activate", "test-token"); rec.Code != http.StatusBadRequest || decodeError(t, rec).Error.Code != "INVALID_ARGUMENT" {
		t.Fatalf("非法别名 = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, s.Handler(), "GET", "/v1/gateway/upstreams/corp/activate", "test-token"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("错误方法 = %d", rec.Code)
	}
	// 网关 404（别名未定义）→ 本地 404 语义，不是 502
	fake.err = &gatewayclient.Error{Operation: "/admin/upstreams/nope/activate", Status: http.StatusNotFound}
	if rec := doReq(t, s.Handler(), "POST", "/v1/gateway/upstreams/nope/activate", "test-token"); rec.Code != http.StatusNotFound {
		t.Fatalf("别名未定义应映射 404, got %d body=%s", rec.Code, rec.Body.String())
	}
	fake.err = nil
}

func TestGatewayWithoutAdminTokenReturns503(t *testing.T) {
	s := newTestServer(t, "test-token")
	if rec := doReq(t, s.Handler(), "GET", "/v1/gateway/config", "test-token"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured gateway = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGatewayDependencyFailureUses502Envelope(t *testing.T) {
	cfg := &config.Config{ListenAddr: ":0", DBPath: filepath.Join(t.TempDir(), "test.db"), LogLevel: "info", APIToken: "test-token"}
	store, err := storage.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	fake := &fakeGatewayClient{err: &gatewayclient.Error{Status: http.StatusBadGateway, Remote: http.StatusUnauthorized, Err: errors.New("remote status 401")}}
	s := newServerWithGatewayFake(cfg, store, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), fake)
	rec := doReq(t, s.Handler(), "GET", "/v1/gateway/config", "test-token")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("gateway error = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := decodeError(t, rec); got.Error.Code != "INTERNAL" || got.Error.Status != http.StatusBadGateway {
		t.Fatalf("error=%+v", got.Error)
	}
	if strings.Contains(rec.Body.String(), "401") {
		t.Fatalf("remote status leaked: %s", rec.Body.String())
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
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/admin/upstreams/corp/activate" || r.Method != http.MethodPost {
					t.Errorf("网关收到意外请求 %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(tc.remote)
				_, _ = w.Write([]byte("{\"error\":{\"code\":\"upstream_alias_not_found\",\"message\":\"remote-body\"}}"))
			}))
			defer gateway.Close()

			client, err := gatewayclient.NewHTTPClient(gateway.URL, gateway.URL, "fixture-value", gateway.Client())
			if err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{ListenAddr: ":0", DBPath: filepath.Join(t.TempDir(), "test.db"), LogLevel: "info", APIToken: "test-token"}
			store, err := storage.Open(context.Background(), cfg.DBPath)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			s := newServerWithGatewayFake(cfg, store, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), client)

			rec := doReq(t, s.Handler(), "POST", "/v1/gateway/upstreams/corp/activate", "test-token")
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
	store, err := storage.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := newServer(cfg, store, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.recordAudit(ctx, "test.audit", "container:c1", map[string]any{"version": 1})

	db, err := sql.Open("sqlite", cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM audit_logs WHERE action = ?", "test.audit").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("audit count=%d, want 1", count)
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

func (f *httpFakeOperator) Provision(_ context.Context, spec k8s.WorkerSpec) (k8s.ObjectRefs, error) {
	f.mu.Lock()
	f.provisionCalls++
	f.mu.Unlock()
	return k8s.ObjectRefs{Namespace: spec.Namespace, Deployment: spec.ContainerID, Service: spec.ContainerID, ConfigMap: spec.ContainerID + "-config", PVCs: []string{spec.ContainerID + "-workspace", spec.ContainerID + "-codex", spec.ContainerID + "-paseo"}}, nil
}
func (*httpFakeOperator) Adopt(context.Context, k8s.WorkerSpec) (k8s.ObjectRefs, error) {
	return k8s.ObjectRefs{}, nil
}
func (f *httpFakeOperator) Reconcile(ctx context.Context, spec k8s.WorkerSpec) (k8s.ReconcileResult, error) {
	refs, err := f.Provision(ctx, spec)
	return k8s.ReconcileResult{Refs: refs}, err
}
func (*httpFakeOperator) ListManaged(context.Context) ([]k8s.ObjectRefs, error)    { return nil, nil }
func (*httpFakeOperator) MarkOrphan(context.Context, k8s.ObjectRefs) (bool, error) { return false, nil }
func (f *httpFakeOperator) Scale(_ context.Context, _ k8s.ObjectRefs, to int32) error {
	f.mu.Lock()
	f.scaleCalls++
	f.lastScaleTo = to
	f.mu.Unlock()
	return nil
}
func (f *httpFakeOperator) Restart(context.Context, k8s.ObjectRefs) error {
	f.mu.Lock()
	f.restartCalls++
	f.mu.Unlock()
	return nil
}
func (f *httpFakeOperator) DeleteWithPVCs(context.Context, k8s.ObjectRefs) error {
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

func (f httpFakeWaiter) WaitReady(context.Context, k8s.ObjectRefs) error { return f.err }

type httpFakeRegistrar struct {
	mu                             sync.Mutex
	registerCalls, unregisterCalls int
	err                            error
}

func (f *httpFakeRegistrar) Register(context.Context, string, k8s.ObjectRefs) error {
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
func (f *httpFakeRegistrar) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.registerCalls, f.unregisterCalls
}

func newCreatorTestServer(t *testing.T, op *httpFakeOperator, reg lifecycle.RuntimeRegistrar) (*Server, *storage.Store) {
	t.Helper()
	cfg := &config.Config{ListenAddr: ":0", DBPath: filepath.Join(t.TempDir(), "test.db"), LogLevel: "info", APIToken: "test-token", K8sNamespace: "agents", WorkerImageRepository: "ghcr.io/example/codex-worker", WorkerImageTag: "baseline-v2.15", WorkerSecretName: "happy-secrets", MaxContainers: 10}
	store, err := storage.Open(context.Background(), cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	creator := lifecycle.NewCreator(store, op, httpFakeWaiter{}, reg, cfg, logger)
	return NewServerWithCreator(cfg, store, nil, logger, creator), store
}

func TestCreateContainerRouteAndIdempotency(t *testing.T) {
	op := &httpFakeOperator{}
	reg := &httpFakeRegistrar{}
	s, store := newCreatorTestServer(t, op, reg)
	body := `{"name":"worker","framework":"codex","config":{}}`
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
	req2 := httptest.NewRequest(http.MethodPost, "/v1/containers", strings.NewReader(body))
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
	bad := doBodyReq(t, s.Handler(), http.MethodPost, "/v1/containers", "test-token", `{"name":"other","framework":"pi"}`)
	if bad.Code != http.StatusUnprocessableEntity || decodeError(t, bad).Error.Code != "MODEL_UNAVAILABLE" {
		t.Fatalf("unsupported=%d body=%s", bad.Code, bad.Body.String())
	}
}

// #117 语义拆分：release = Scale 0 停算力保对象（幂等）；
// DELETE = purge 真删除（confirm 二次确认，前置 released）。
func TestReleaseRouteScalesToZeroKeepsObjects(t *testing.T) {
	ctx := context.Background()
	op := &httpFakeOperator{}
	reg := &httpFakeRegistrar{}
	s, store := newCreatorTestServer(t, op, reg)
	container := &storage.Container{ID: "ctr-release", Name: "release-worker", Framework: "codex", Status: "running"}
	if err := store.CreateContainer(ctx, container); err != nil {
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
	calls, to := op.scaleStats()
	if calls != 1 || to != 0 {
		t.Fatalf("scale 期望恰好一次至 0，got calls=%d to=%d", calls, to)
	}
	if _, unregisters := reg.counts(); unregisters != 1 {
		t.Fatalf("release 应注销 IPC 注册，unregister=%d", unregisters)
	}
	// 幂等：重复 release 仍 202，不重复 Scale
	rec = doReq(t, s.Handler(), http.MethodPost, "/v1/containers/ctr-release/release", "test-token")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("idempotent release=%d body=%s", rec.Code, rec.Body.String())
	}
	if calls, _ = op.scaleStats(); calls != 1 {
		t.Fatalf("重复 release 不应再 Scale，calls=%d", calls)
	}
}

func TestRestartRouteRollingRebuildGuardsStatus(t *testing.T) {
	ctx := context.Background()
	op := &httpFakeOperator{}
	reg := &httpFakeRegistrar{}
	s, store := newCreatorTestServer(t, op, reg)
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-run", Name: "run-worker", Framework: "codex", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-rel", Name: "rel-worker", Framework: "codex", Status: "released"}); err != nil {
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
	running := &storage.Container{ID: "ctr-purge", Name: "purge-worker", Framework: "codex", Status: "running"}
	if err := store.CreateContainer(ctx, running); err != nil {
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

	// released + confirm → 202，行真删（ADR 0013：后续 GET 404），DeleteWithPVCs 恰一次
	if err := s.creator.Release(ctx, "ctr-purge"); err != nil {
		t.Fatal(err)
	}
	rec = doReq(t, s.Handler(), http.MethodDelete, "/v1/containers/ctr-purge?confirm=ctr-purge", "test-token")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("purge=%d body=%s", rec.Code, rec.Body.String())
	}
	if op.purgeCount() != 1 {
		t.Fatalf("DeleteWithPVCs calls=%d", op.purgeCount())
	}
	if _, err := store.GetContainer(ctx, "ctr-purge"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("purge 后容器行应删除（ADR 0013），got err=%v", err)
	}
	// 行已删除后重复 purge → 404（资源不存在）
	rec = doReq(t, s.Handler(), http.MethodDelete, "/v1/containers/ctr-purge?confirm=ctr-purge", "test-token")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("重复 purge=%d body=%s，want 404", rec.Code, rec.Body.String())
	}
}

// TestSessionStartWakesReleased released 容器的 session start 同步唤醒后建会话；
// failed 容器显式 409 INVALID_STATE（#117）。
func TestSessionStartWakesReleased(t *testing.T) {
	ctx := context.Background()
	op := &httpFakeOperator{}
	reg := &httpFakeRegistrar{}
	s, store := newCreatorTestServer(t, op, reg)
	s.sessMgr = session.NewManager(testRuntime{}, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	released := &storage.Container{ID: "ctr-wake", Name: "ctr-wake", Framework: "codex", Status: "released"}
	if err := store.CreateContainer(ctx, released); err != nil {
		t.Fatal(err)
	}

	rec := doBodyReq(t, s.Handler(), http.MethodPost, "/v1/containers/ctr-wake/session", "test-token", `{"model":"model-a","input":"hi"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("session on released=%d body=%s", rec.Code, rec.Body.String())
	}
	got, err := store.GetContainer(ctx, "ctr-wake")
	if err != nil || got.Status != "running" {
		t.Fatalf("唤醒后应 running，got=%+v err=%v", got, err)
	}
	if registers, _ := reg.counts(); registers < 1 {
		t.Fatalf("唤醒重路径应注册 IPC，registers=%d", registers)
	}

	// failed 容器拒 409（重试循环负责恢复，会话入口不自作主张）
	failed := &storage.Container{ID: "ctr-fail", Name: "ctr-fail", Framework: "codex", Status: "failed"}
	if err := store.CreateContainer(ctx, failed); err != nil {
		t.Fatal(err)
	}
	rec = doBodyReq(t, s.Handler(), http.MethodPost, "/v1/containers/ctr-fail/session", "test-token", `{"model":"model-a"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("session on failed=%d body=%s", rec.Code, rec.Body.String())
	}
	if code := decodeError(t, rec).Error.Code; code != "INVALID_STATE" {
		t.Fatalf("code=%s", code)
	}
}

// TestContainerDetailActivitySnapshot 活动快照一等字段（#117）：
// 未装配提供方省略；装配后两字段完整（turns null = unknown）。
func TestContainerDetailActivitySnapshot(t *testing.T) {
	ctx := context.Background()
	s := newTestServer(t, "test-token")
	if err := s.store.CreateContainer(ctx, &storage.Container{ID: "c-act", Name: "act", Framework: "codex", Status: "running"}); err != nil {
		t.Fatal(err)
	}

	rec := doReq(t, s.Handler(), "GET", "/v1/containers/c-act", "test-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("detail = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `"activitySnapshot"`) {
		t.Fatalf("未装配提供方不应含 activitySnapshot: %s", rec.Body.String())
	}

	turns := 2
	s.SetActivityProvider(func(_ context.Context, _ string) (lifecycle.ActivitySnapshot, error) {
		return lifecycle.ActivitySnapshot{Turns: &turns, ChannelState: "healthy"}, nil
	})
	rec = doReq(t, s.Handler(), "GET", "/v1/containers/c-act", "test-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("detail = %d", rec.Code)
	}
	var detail struct {
		Activity *lifecycle.ActivitySnapshot `json:"activitySnapshot"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Activity == nil || detail.Activity.Turns == nil || *detail.Activity.Turns != 2 || detail.Activity.ChannelState != "healthy" {
		t.Fatalf("activity=%+v", detail.Activity)
	}
}

// TestContainerDetailRuntimeSnapshot 容器详情 runtime 一等字段：tcp 态提供方
// 注入快照（无句柄 → unregistered 也返回）；stdio 态未装配则省略字段（#88）。
func TestContainerDetailRuntimeSnapshot(t *testing.T) {
	ctx := context.Background()
	s := newTestServer(t, "test-token")
	if err := s.store.CreateContainer(ctx, &storage.Container{ID: "c-rt", Name: "rt", Framework: "codex", Status: "running"}); err != nil {
		t.Fatal(err)
	}

	// 未装配提供方（stdio 形态）：字段省略
	rec := doReq(t, s.Handler(), "GET", "/v1/containers/c-rt", "test-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("detail = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `"runtime"`) {
		t.Fatalf("stdio 形态不应含 runtime 字段: %s", rec.Body.String())
	}

	// 装配提供方（tcp 形态）：快照一等字段
	hb := time.Unix(1700000000, 0).UTC()
	s.SetRuntimeSnapshotProvider(func(containerID string) (runtime.Snapshot, bool) {
		if containerID != "c-rt" {
			return runtime.Snapshot{State: runtime.StateUnregistered, Transport: "tcp"}, false
		}
		return runtime.Snapshot{
			State: runtime.StateHealthy, Transport: "tcp",
			RuntimeInstanceID: "ri-1", RuntimeVersion: "0.1.0", PodUID: "pod-1",
			LastHeartbeatAt: &hb, LastErrorClass: "",
		}, true
	})
	rec = doReq(t, s.Handler(), "GET", "/v1/containers/c-rt", "test-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("detail = %d", rec.Code)
	}
	var detail struct {
		Runtime *runtime.Snapshot `json:"runtime"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Runtime == nil || detail.Runtime.State != runtime.StateHealthy ||
		detail.Runtime.RuntimeInstanceID != "ri-1" || detail.Runtime.Transport != "tcp" {
		t.Fatalf("runtime 快照不符: %+v", detail.Runtime)
	}
	if strings.Contains(rec.Body.String(), "token") {
		t.Fatalf("详情响应疑似含凭据: %s", rec.Body.String())
	}
	// 无心跳（connecting 零值快照）：lastHeartbeatAt 省略——不输出
	// 0001-01-01 伪时间（review #90 F4）
	s.SetRuntimeSnapshotProvider(func(string) (runtime.Snapshot, bool) {
		return runtime.Snapshot{State: runtime.StateConnecting, Transport: "tcp"}, true
	})
	rec = doReq(t, s.Handler(), "GET", "/v1/containers/c-rt", "test-token")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "0001-01-01") {
		t.Fatalf("零值心跳泄漏: %d %s", rec.Code, rec.Body.String())
	}
}

func TestRouteMethodsAndAllow(t *testing.T) {
	s := newTestServer(t, "test-token")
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
}
