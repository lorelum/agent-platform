package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func loginSession(t *testing.T, h http.Handler, origin string) *http.Cookie {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://console.example/v1/auth/login", strings.NewReader(`{"token":"test-token"}`))
	req.Header.Set("Content-Type", "application/json")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("login = %d %s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("login cookies = %d", len(cookies))
	}
	return cookies[0]
}

func sessionRequest(method, path string, cookie *http.Cookie, origin string) *http.Request {
	req := httptest.NewRequest(method, "http://console.example"+path, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	return req
}

func serveSession(s *Server, method, path string, cookie *http.Cookie, origin string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, sessionRequest(method, path, cookie, origin))
	return rec
}

func TestLoginSessionCookieAndCookieAuth(t *testing.T) {
	s := newTestServer(t, "test-token")
	cookie := loginSession(t, s.Handler(), "")
	if cookie.Name != managementSessionCookie || cookie.Value == "" {
		t.Fatalf("cookie=%+v", cookie)
	}
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/" || cookie.Secure {
		t.Fatalf("cookie attributes=%+v", cookie)
	}
	if cookie.MaxAge != int(managementSessionTTL/time.Second) {
		t.Fatalf("maxAge=%d", cookie.MaxAge)
	}
	if rec := serveSession(s, http.MethodGet, "/v1/auth/session", cookie, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("session = %d %s", rec.Code, rec.Body.String())
	}
	if rec := serveSession(s, http.MethodGet, "/v1/containers", cookie, ""); rec.Code != http.StatusOK {
		t.Fatalf("cookie list = %d %s", rec.Code, rec.Body.String())
	}
	// Same-origin cookie write passes CSRF; creator is nil in this fixture, so the
	// handler-specific failure is 503 (never 403).
	if rec := serveSession(s, http.MethodPost, "/v1/containers", cookie, "http://console.example"); rec.Code == http.StatusForbidden {
		t.Fatalf("same-origin write rejected: %s", rec.Body.String())
	}
	if rec := serveSession(s, http.MethodPost, "/v1/containers", cookie, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("missing-origin cookie write = %d, want 403", rec.Code)
	} else if decodeError(t, rec).Error.Code != "FORBIDDEN" {
		t.Fatalf("missing-origin code=%s", decodeError(t, rec).Error.Code)
	}
	if rec := serveSession(s, http.MethodPost, "/v1/containers", cookie, "https://evil.example"); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin cookie write = %d, want 403", rec.Code)
	}
}

func TestLogoutInvalidatesAndClearsCookie(t *testing.T) {
	s := newTestServer(t, "test-token")
	cookie := loginSession(t, s.Handler(), "")
	rec := serveSession(s, http.MethodDelete, "/v1/auth/session", cookie, "http://console.example")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("logout = %d %s", rec.Code, rec.Body.String())
	}
	cleared := rec.Result().Cookies()
	if len(cleared) != 1 || cleared[0].Value != "" || cleared[0].MaxAge >= 0 {
		t.Fatalf("clear cookie=%+v", cleared)
	}
	if old := serveSession(s, http.MethodGet, "/v1/containers", cookie, ""); old.Code != http.StatusUnauthorized {
		t.Fatalf("revoked session = %d, want 401", old.Code)
	}
	// Unknown/expired cookies are cleared idempotently, but cross-origin DELETE
	// must not let another site log the browser out.
	unknown := &http.Cookie{Name: managementSessionCookie, Value: "unknown"}
	if rec := serveSession(s, http.MethodDelete, "/v1/auth/session", unknown, "http://console.example"); rec.Code != http.StatusNoContent {
		t.Fatalf("idempotent logout = %d", rec.Code)
	}
	if rec := serveSession(s, http.MethodDelete, "/v1/auth/session", cookie, "https://evil.example"); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin logout = %d, want 403", rec.Code)
	}
}

func TestLoginRejectsCrossOriginAndAllowsBearer(t *testing.T) {
	s := newTestServer(t, "test-token")
	req := httptest.NewRequest(http.MethodPost, "http://console.example/v1/auth/login", strings.NewReader(`{"token":"test-token"}`))
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || len(rec.Result().Cookies()) != 0 {
		t.Fatalf("cross-origin login = %d cookies=%d", rec.Code, len(rec.Result().Cookies()))
	}
	if rec := doReq(t, s.Handler(), http.MethodGet, "/v1/containers", "test-token"); rec.Code != http.StatusOK {
		t.Fatalf("bearer script = %d", rec.Code)
	}
}

func TestSessionExpiryAndTokenRotation(t *testing.T) {
	s := newTestServer(t, "test-token")
	cookie := loginSession(t, s.Handler(), "")
	s.sessions.now = func() time.Time { return time.Now().Add(managementSessionTTL + time.Minute) }
	if rec := serveSession(s, http.MethodGet, "/v1/containers", cookie, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired session = %d, want 401", rec.Code)
	}

	s.sessions.now = time.Now
	cookie = loginSession(t, s.Handler(), "")
	s.cfg.APIToken = "rotated-token"
	if rec := serveSession(s, http.MethodGet, "/v1/containers", cookie, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("rotated token session = %d, want 401", rec.Code)
	}
	if rec := doReq(t, s.Handler(), http.MethodGet, "/v1/containers", "rotated-token"); rec.Code != http.StatusOK {
		t.Fatalf("rotated bearer = %d", rec.Code)
	}
}

func TestSessionCookieSecureBehindHTTPSProxy(t *testing.T) {
	s := newTestServer(t, "test-token")
	req := httptest.NewRequest(http.MethodPost, "http://console.example/v1/auth/login", strings.NewReader(`{"token":"test-token"}`))
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("login = %d", rec.Code)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure {
		t.Fatalf("secure cookie=%+v", cookies)
	}
}
