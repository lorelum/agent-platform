package httpapi

import (
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"net/http"
	"time"
)

func (s *Server) accountRoutes() {
	s.mux.Handle("/v1/account", s.requireUser(methodHandler("PATCH", s.handleRenameAccount)))
	s.mux.Handle("/v1/account/password", s.requireUser(methodHandler("POST", s.handleChangePassword)))
	s.mux.Handle("/v1/users", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{"GET": s.handleListUsers, "POST": s.handleCreateUser})))
	s.mux.Handle("/v1/users/{userID}", s.requireAuth(methodHandler("PATCH", s.handleEnableUser)))
	s.mux.Handle("/v1/users/{userID}/password", s.requireAuth(methodHandler("POST", s.handleResetPassword)))
}
func accountRequest(w http.ResponseWriter, r *http.Request, dst any) bool {
	w.Header().Set("Cache-Control", "no-store")
	if err := decodeJSON(w, r, dst); err != nil {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "invalid account request")
		return false
	}
	return true
}
func (s *Server) handleRenameAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
	}
	if !accountRequest(w, r, &req) {
		return
	}
	u, err := s.accounts.Rename(r.Context(), currentAccount(r).ID, req.Username)
	if err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, 200, u)
}
func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		CurrentPassword string `json:"currentPassword"`
		Password        string `json:"password"`
	}
	if !accountRequest(w, r, &req) {
		return
	}
	_, cred, err := s.accounts.ChangePassword(r.Context(), currentAccount(r).ID, req.CurrentPassword, req.Password)
	if err != nil {
		if errors.Is(err, accounts.ErrForbidden) {
			writeAPIError(w, http.StatusForbidden, "FORBIDDEN", "当前密码不正确，请填写当前账号登录时使用的密码；首次改密请使用该账号的临时密码。")
			return
		}
		writeAccountError(w, err)
		return
	}
	if r.Header.Get("Authorization") == "" {
		if oldToken := s.sessionCookieToken(r); oldToken != "" {
			s.sessions.revoke(oldToken)
			if renewed, issueErr := s.sessions.issue(cred); issueErr == nil {
				http.SetCookie(w, s.managementCookie(r, renewed, int(managementSessionTTL/time.Second)))
				w.WriteHeader(204)
				return
			}
		}
	}
	http.SetCookie(w, s.managementCookie(r, "", -1))
	w.WriteHeader(204)
}
func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	users, err := s.accounts.List(r.Context(), currentAccount(r).ID)
	if err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"items": users})
}
func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
	}
	if !accountRequest(w, r, &req) {
		return
	}
	u, err := s.accounts.Create(r.Context(), currentAccount(r).ID, req.Username)
	if err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, 201, u)
}
func (s *Server) handleEnableUser(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if !accountRequest(w, r, &req) {
		return
	}
	if req.Enabled == nil {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "enabled is required")
		return
	}
	if s.creator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "account worker operations unavailable")
		return
	}
	u, err := s.creator.SetUserEnabled(r.Context(), s.accounts, currentAccount(r).ID, r.PathValue("userID"), *req.Enabled)
	if err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, 200, u)
}
func (s *Server) handleResetPassword(w http.ResponseWriter, r *http.Request) {
	if !accountRequest(w, r, &struct{}{}) {
		return
	}
	result, err := s.accounts.ResetPassword(r.Context(), currentAccount(r).ID, r.PathValue("userID"))
	if err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, 200, result)
}
