package http

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/lorelum/agent-platform/internal/config"
	"github.com/lorelum/agent-platform/internal/storage"
)

func newTestServer(t *testing.T, apiToken string) *Server {
	t.Helper()
	cfg := &config.Config{
		ListenAddr: ":0",
		DBPath:     filepath.Join(t.TempDir(), "test.db"),
		LogLevel:   "info",
		APIToken:   apiToken,
	}
	ctx := context.Background()
	store, err := storage.Open(ctx, cfg.DBPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return NewServer(cfg, store, nil, logger) // sessMgr nil（测试不涉会话）
}

func doReq(t *testing.T, h http.Handler, method, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestHealthz(t *testing.T) {
	s := newTestServer(t, "test-token")
	rec := doReq(t, s.Handler(), "GET", "/healthz", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz = %d, want 200", rec.Code)
	}
	var body map[string]string
	json.Unmarshal(rec.Body.Bytes(), &body)
	if body["status"] != "ok" {
		t.Errorf("healthz body = %v, want status:ok", body)
	}
}

func TestReadyz(t *testing.T) {
	s := newTestServer(t, "test-token")
	rec := doReq(t, s.Handler(), "GET", "/readyz", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("readyz = %d, want 200（存储可达）", rec.Code)
	}
}

func TestAuthRequired(t *testing.T) {
	s := newTestServer(t, "test-token")
	// 无 token → 401
	if rec := doReq(t, s.Handler(), "GET", "/api/agents", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("无 token = %d, want 401", rec.Code)
	}
	// 错 token → 401
	if rec := doReq(t, s.Handler(), "GET", "/api/agents", "wrong"); rec.Code != http.StatusUnauthorized {
		t.Errorf("错 token = %d, want 401", rec.Code)
	}
	// 对 token → 200
	if rec := doReq(t, s.Handler(), "GET", "/api/agents", "test-token"); rec.Code != http.StatusOK {
		t.Errorf("对 token = %d, want 200", rec.Code)
	}
}

func TestAuthFailClosedNoToken(t *testing.T) {
	// 未配置 token → /api 全拒（fail-closed，不留洞）
	s := newTestServer(t, "")
	rec := doReq(t, s.Handler(), "GET", "/api/agents", "")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("无 token 配置 = %d, want 401（fail-closed）", rec.Code)
	}
}

func TestListAgents(t *testing.T) {
	s := newTestServer(t, "test-token")
	// 先存一个 container
	ctx := context.Background()
	if err := s.store.CreateContainer(ctx, &storage.Container{
		ID: "ag-1", Name: "codex-worker-1", Framework: "codex", Status: "creating",
	}); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	rec := doReq(t, s.Handler(), "GET", "/api/agents", "test-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d, want 200", rec.Code)
	}
	var agents []map[string]interface{}
	json.Unmarshal(rec.Body.Bytes(), &agents)
	if len(agents) != 1 || agents[0]["name"] != "codex-worker-1" {
		t.Errorf("list agents = %v, want 1 条 codex-worker-1", agents)
	}
	if _, ok := agents[0]["k8s_worker"]; ok {
		t.Error("legacy k8s_worker must not be exposed")
	}
}
