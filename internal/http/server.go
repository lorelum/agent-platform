// Package http 控制面 HTTP 层：路由 + 中间件骨架 + 健康探针 + 认证。
//
// ADR 0001：net/http（stdlib 1.22+ ServeMux），不引重型框架；WS/SSE 通道
// P2 接（agent 会话流式）。前端认证闭环 P1 做（登录框存 token / cookie 会话）——
// 控制面即远程，洞不留 P6。
package http

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/lorelum/agent-platform/internal/config"
	"github.com/lorelum/agent-platform/internal/storage"
)

// Server 控制面 HTTP 服务。
type Server struct {
	cfg    *config.Config
	store  *storage.Store
	logger *slog.Logger
	mux    *http.ServeMux
}

// NewServer 组装 HTTP 服务（路由 + 中间件）。
func NewServer(cfg *config.Config, store *storage.Store, logger *slog.Logger) *Server {
	s := &Server{
		cfg:    cfg,
		store:  store,
		logger: logger,
		mux:    http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) routes() {
	// 健康探针：/healthz 存活（对齐 openapi getHealth）、/readyz 就绪（依赖存储）
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /readyz", s.handleReadyz)

	// /api 前缀走认证（控制面即远程；token 由 env 注入，见 auth）
	s.mux.Handle("GET /api/agents", s.requireAuth(http.HandlerFunc(s.handleListAgents)))
}

// Handler 暴露给 http.Server / 测试。
func (s *Server) Handler() http.Handler { return s.mux }

// ---- 探针 ----

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		s.logger.Error("readyz 存储不可达", "err", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

// ---- 认证（P1 最小闭环：Bearer token，env 注入）----

// requireAuth 校验 Authorization: Bearer <token>（与 env CONTROL_PLANE_TOKEN 比对）。
// 无 token env = 拒绝所有 /api（fail-closed，远程暴露不留洞）。
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expected := s.cfg.APIToken
		if expected == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "API token 未配置"})
			return
		}
		got := bearerToken(r)
		if !constantTimeEq(got, expected) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func bearerToken(r *http.Request) string {
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if len(h) > len(prefix) && h[:len(prefix)] == prefix {
		return h[len(prefix):]
	}
	return ""
}

// constantTimeEq 常数时间比较（防时序侧信道）。
func constantTimeEq(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// ---- API handler（最小集：agents 列表，对齐契约方向）----

func (s *Server) handleListAgents(w http.ResponseWriter, r *http.Request) {
	agents, err := s.store.ListAgents(r.Context())
	if err != nil {
		s.logger.Error("list agents", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
		return
	}
	writeJSON(w, http.StatusOK, agents)
}

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
