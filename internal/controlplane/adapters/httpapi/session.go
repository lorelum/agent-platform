package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	managementSessionCookie = "ap_console_session"
	managementSessionTTL    = 8 * time.Hour
	maxManagementSessions   = 256
	loginWindow             = time.Minute
	maxLoginAttempts        = 10
)

type managementSession struct {
	createdAt  time.Time
	expiresAt  time.Time
	credential accounts.Credential
}
type loginAttempts struct {
	count     int
	expiresAt time.Time
}
type sessionStore struct {
	mu       sync.Mutex
	byHash   map[[32]byte]managementSession
	attempts map[string]loginAttempts
	now      func() time.Time
}

func newSessionStore() *sessionStore {
	return &sessionStore{byHash: make(map[[32]byte]managementSession), attempts: make(map[string]loginAttempts), now: time.Now}
}
func (st *sessionStore) clock() time.Time { return st.now() }
func (st *sessionStore) issue(credential accounts.Credential) (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate session: %w", err)
	}
	value := base64.RawURLEncoding.EncodeToString(raw[:])
	now := st.clock()
	st.mu.Lock()
	defer st.mu.Unlock()
	for key, sess := range st.byHash {
		if !now.Before(sess.expiresAt) {
			delete(st.byHash, key)
		}
	}
	if len(st.byHash) >= maxManagementSessions {
		st.evictOldestLocked()
	}
	st.byHash[sha256.Sum256([]byte(value))] = managementSession{now, now.Add(managementSessionTTL), credential}
	return value, nil
}
func (st *sessionStore) evictOldestLocked() {
	var oldestKey [32]byte
	var oldest time.Time
	for key, sess := range st.byHash {
		if oldest.IsZero() || sess.createdAt.Before(oldest) {
			oldestKey, oldest = key, sess.createdAt
		}
	}
	delete(st.byHash, oldestKey)
}
func (st *sessionStore) validate(value string) (accounts.Credential, bool) {
	key := sha256.Sum256([]byte(value))
	st.mu.Lock()
	defer st.mu.Unlock()
	sess, ok := st.byHash[key]
	if !ok {
		return accounts.Credential{}, false
	}
	if !st.clock().Before(sess.expiresAt) {
		delete(st.byHash, key)
		return accounts.Credential{}, false
	}
	return sess.credential, true
}
func (st *sessionStore) revoke(value string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.byHash, sha256.Sum256([]byte(value)))
}

// Limit the actual peer, not a submitted username or untrusted forwarding header.
// A bounded table rejects new peers when full rather than allowing eviction bypass.
func (st *sessionStore) allowLogin(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	now := st.clock()
	st.mu.Lock()
	defer st.mu.Unlock()
	for key, item := range st.attempts {
		if !now.Before(item.expiresAt) {
			delete(st.attempts, key)
		}
	}
	item, ok := st.attempts[host]
	if !ok {
		if len(st.attempts) >= 4096 {
			return false
		}
		item.expiresAt = now.Add(loginWindow)
	}
	if item.count >= maxLoginAttempts {
		return false
	}
	item.count++
	st.attempts[host] = item
	return true
}
func (s *Server) sessionCookieToken(r *http.Request) string {
	cookie, err := r.Cookie(managementSessionCookie)
	if err != nil {
		return ""
	}
	return cookie.Value
}

type accountContextKey struct{}

func currentAccount(r *http.Request) accounts.User {
	return r.Context().Value(accountContextKey{}).(accounts.User)
}
func (s *Server) requireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.accounts == nil {
			writeAPIError(w, 401, "UNAUTHORIZED", "unauthorized")
			return
		}
		var u accounts.User
		var err error
		if r.Header.Get("Authorization") != "" {
			if s.cfg == nil || s.cfg.APIToken == "" || !constantTimeEq(bearerToken(r), s.cfg.APIToken) {
				writeAPIError(w, 401, "UNAUTHORIZED", "unauthorized")
				return
			}
			u, err = s.accounts.Administrator(r.Context())
		} else {
			c, ok := s.sessions.validate(s.sessionCookieToken(r))
			if !ok {
				writeAPIError(w, 401, "UNAUTHORIZED", "unauthorized")
				return
			}
			u, err = s.accounts.Session(r.Context(), c)
			if err == nil && unsafeMethod(r.Method) && !sameOrigin(r) {
				writeAPIError(w, 403, "FORBIDDEN", "cross-origin request rejected")
				return
			}
		}
		if err != nil {
			writeAccountError(w, err)
			return
		}
		if u.MustChangePassword && r.URL.Path != "/v1/auth/session" && r.URL.Path != "/v1/account/password" {
			writeAPIError(w, 403, "FORBIDDEN", "password change required")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), accountContextKey{}, u)))
	})
}

// Existing global business routes remain administrator-only until resource ownership is implemented.
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return s.requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !currentAccount(r).Admin {
			writeAPIError(w, 403, "FORBIDDEN", "administrator required")
			return
		}
		next.ServeHTTP(w, r)
	}))
}
func unsafeMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return false
	default:
		return true
	}
}
func sameOrigin(r *http.Request) bool {
	raw := strings.TrimSpace(r.Header.Get("Origin"))
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host) && strings.EqualFold(u.Scheme, requestScheme(r))
}
func requestScheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	for _, value := range strings.Split(r.Header.Get("X-Forwarded-Proto"), ",") {
		if strings.EqualFold(strings.TrimSpace(value), "https") {
			return "https"
		}
	}
	return "http"
}
func requestHTTPS(r *http.Request) bool { return requestScheme(r) == "https" }
func (s *Server) managementCookie(r *http.Request, value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: managementSessionCookie, Value: value, Path: "/", HttpOnly: true, Secure: requestHTTPS(r), SameSite: http.SameSiteStrictMode, MaxAge: maxAge}
}
func writeAccountError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, accounts.ErrUnauthorized):
		writeAPIError(w, 401, "UNAUTHORIZED", "unauthorized")
	case errors.Is(err, accounts.ErrForbidden):
		writeAPIError(w, 403, "FORBIDDEN", "account operation forbidden")
	default:
		writeMappedAPIError(w, err)
	}
}
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Header.Get("Origin") != "" && !sameOrigin(r) {
		writeAPIError(w, 403, "FORBIDDEN", "cross-origin request rejected")
		return
	}
	if !s.sessions.allowLogin(r.RemoteAddr) {
		w.Header().Set("Retry-After", "60")
		writeAPIError(w, 429, "RATE_LIMITED", "login rate limited")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeAPIError(w, 400, "INVALID_ARGUMENT", "invalid login request")
		return
	}
	if s.accounts == nil {
		writeAPIError(w, 401, "UNAUTHORIZED", "unauthorized")
		return
	}
	u, c, err := s.accounts.Authenticate(r.Context(), req.Username, req.Password)
	if err != nil {
		writeAccountError(w, err)
		return
	}
	value, err := s.sessions.issue(c)
	if err != nil {
		writeAPIError(w, 500, "INTERNAL", "internal server error")
		return
	}
	http.SetCookie(w, s.managementCookie(r, value, int(managementSessionTTL/time.Second)))
	writeJSON(w, 200, u)
}
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, currentAccount(r))
}
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	hasCookie := s.sessionCookieToken(r) != ""
	if (hasCookie || r.Header.Get("Origin") != "") && !sameOrigin(r) {
		writeAPIError(w, 403, "FORBIDDEN", "cross-origin request rejected")
		return
	}
	s.sessions.revoke(s.sessionCookieToken(r))
	http.SetCookie(w, s.managementCookie(r, "", -1))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(204)
}
