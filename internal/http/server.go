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
	"github.com/lorelum/agent-platform/internal/session"
	"github.com/lorelum/agent-platform/internal/storage"
)

// Server 控制面 HTTP 服务。
type Server struct {
	cfg     *config.Config
	store   *storage.Store
	sessMgr *session.Manager
	logger  *slog.Logger
	mux     *http.ServeMux
}

// NewServer 组装 HTTP 服务（路由 + 中间件）。
func NewServer(cfg *config.Config, store *storage.Store, sessMgr *session.Manager, logger *slog.Logger) *Server {
	s := &Server{
		cfg:     cfg,
		store:   store,
		sessMgr: sessMgr,
		logger:  logger,
		mux:     http.NewServeMux(),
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
	s.mux.Handle("POST /api/sessions", s.requireAuth(http.HandlerFunc(s.handleStartSession)))
	s.mux.Handle("POST /api/sessions/{id}/steer", s.requireAuth(http.HandlerFunc(s.handleSteerSession)))
	s.mux.Handle("POST /api/sessions/{id}/interrupt", s.requireAuth(http.HandlerFunc(s.handleInterruptSession)))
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

type AgentCompatView struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Framework string `json:"framework"`
	Status    string `json:"status"`
}

func (s *Server) handleListAgents(w http.ResponseWriter, r *http.Request) {
	containers, err := s.store.ListContainers(r.Context())
	if err != nil {
		s.logger.Error("list containers for legacy agents endpoint", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
		return
	}
	views := make([]AgentCompatView, 0, len(containers))
	for _, c := range containers {
		views = append(views, AgentCompatView{ID: c.ID, Name: c.Name, Framework: c.Framework, Status: c.Status})
	}
	writeJSON(w, http.StatusOK, views)
}

// handleStartSession POST /api/sessions：发起 codex 会话（经 IPC → TS → codex）。
func (s *Server) handleStartSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Agent string `json:"agent"`
		Cwd   string `json:"cwd,omitempty"`
		Model string `json:"model,omitempty"`
		Input string `json:"input"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request: " + err.Error()})
		return
	}
	if req.Agent == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "agent 必填"})
		return
	}
	if s.sessMgr == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "session manager 未就绪"})
		return
	}
	sessionID, err := s.sessMgr.Start(r.Context(), session.StartParams{
		Agent: req.Agent, Cwd: req.Cwd, Model: req.Model, Input: req.Input,
	})
	if err != nil {
		s.logger.Error("start session", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"session_id": sessionID})
}

// handleSteerSession POST /api/sessions/{id}/steer：中途插话。
func (s *Server) handleSteerSession(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	var req struct {
		Input string `json:"input"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request: " + err.Error()})
		return
	}
	if req.Input == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "input 必填"})
		return
	}
	if s.sessMgr == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "session manager 未就绪"})
		return
	}
	if err := s.sessMgr.Steer(r.Context(), sessionID, req.Input); err != nil {
		s.logger.Error("steer session", "session", sessionID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "steered"})
}

// handleInterruptSession POST /api/sessions/{id}/interrupt：打断当前 turn。
func (s *Server) handleInterruptSession(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("id")
	if s.sessMgr == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "session manager 未就绪"})
		return
	}
	if err := s.sessMgr.Interrupt(r.Context(), sessionID); err != nil {
		s.logger.Error("interrupt session", "session", sessionID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "interrupted"})
}

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
