package httpapi

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func generatedPassword(t *testing.T) string {
	t.Helper()
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b[:])
}
func accountRequestTest(s *Server, method, path string, cookie *http.Cookie, body any) *httptest.ResponseRecorder {
	data, _ := json.Marshal(body)
	req := httptest.NewRequest(method, "http://console.example"+path, strings.NewReader(string(data)))
	req.Header.Set("Origin", "http://console.example")
	req.Header.Set("Content-Type", "application/json")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}
func loginNamed(t *testing.T, s *Server, name, password string) *http.Cookie {
	t.Helper()
	rec := accountRequestTest(s, "POST", "/v1/auth/login", nil, map[string]string{"username": name, "password": password})
	if rec.Code != 200 {
		t.Fatalf("login status=%d body=%s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatal("missing cookie")
	}
	return cookies[0]
}
func loginSession(t *testing.T, h http.Handler, origin string) *http.Cookie {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"username": "operator", "password": fixturePassword})
	req := httptest.NewRequest("POST", "http://console.example/v1/auth/login", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("login=%d %s", rec.Code, rec.Body.String())
	}
	return rec.Result().Cookies()[0]
}

// Authorization tests start with an authenticated session. Login and password
// behavior are exercised separately through the HTTP endpoints below.
func authenticatedFixtureCookie(t *testing.T, s *Server, user accounts.User) *http.Cookie {
	t.Helper()
	token, err := s.sessions.issue(accounts.Credential{UserID: user.ID, Revision: user.Revision})
	if err != nil {
		t.Fatal(err)
	}
	return &http.Cookie{Name: managementSessionCookie, Value: token}
}

func createSessionFixtureUser(t *testing.T, s *Server, ctx context.Context, name string) accounts.User {
	t.Helper()
	user := accounts.User{ID: rand.Text(), Username: name, Enabled: true, Revision: 1}
	if err := fixtureStore(s).CreateAccount(ctx, user); err != nil {
		t.Fatal(err)
	}
	return user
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
	if cookie.Name != managementSessionCookie || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/" || cookie.Secure || cookie.MaxAge != int(managementSessionTTL/time.Second) {
		t.Fatalf("cookie attributes invalid: %+v", cookie)
	}
	rec := serveSession(s, "GET", "/v1/auth/session", cookie, "")
	var user accounts.User
	if err := json.Unmarshal(rec.Body.Bytes(), &user); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 200 || user.ID == "" || !user.Admin || user.Username != "operator" {
		t.Fatalf("identity=%s", rec.Body.String())
	}
	for _, forbidden := range []string{"password", "PasswordHash", "Revision"} {
		if strings.Contains(rec.Body.String(), forbidden) {
			t.Fatal("private credential data returned")
		}
	}
	for _, origin := range []string{"", "https://evil.example"} {
		if got := serveSession(s, "POST", "/v1/containers", cookie, origin); got.Code != 403 {
			t.Fatalf("origin protection=%d", got.Code)
		}
	}
	if got := accountRequestTest(s, "PATCH", "/v1/account", cookie, map[string]string{"username": "renamed"}); got.Code != 200 {
		t.Fatalf("same-origin rename=%d", got.Code)
	}
	if got := serveSession(s, "GET", "/v1/auth/session", cookie, ""); got.Code != 200 || !strings.Contains(got.Body.String(), `"username":"renamed"`) {
		t.Fatal("rename revoked session or stale identity")
	}
	old := accountRequestTest(s, "POST", "/v1/auth/login", nil, map[string]string{"username": "operator", "password": fixturePassword})
	if old.Code != 401 {
		t.Fatal("old username accepted")
	}
	_ = loginNamed(t, s, "renamed", fixturePassword)
}
func TestLogoutExpiryAndBearerRotation(t *testing.T) {
	s := newTestServer(t, "test-token")
	cookie := loginSession(t, s.Handler(), "")
	rec := serveSession(s, "DELETE", "/v1/auth/session", cookie, "http://console.example")
	if rec.Code != 204 || rec.Result().Cookies()[0].MaxAge >= 0 {
		t.Fatal("logout did not clear cookie")
	}
	if rec := serveSession(s, "GET", "/v1/auth/session", cookie, ""); rec.Code != 401 {
		t.Fatal("logout session usable")
	}
	cookie = loginSession(t, s.Handler(), "")
	s.sessions.now = func() time.Time { return time.Now().Add(managementSessionTTL + time.Minute) }
	if rec := serveSession(s, "GET", "/v1/auth/session", cookie, ""); rec.Code != 401 {
		t.Fatal("expired session usable")
	}
	s.sessions.now = time.Now
	cookie = loginSession(t, s.Handler(), "")
	s.cfg.APIToken = generatedPassword(t)
	if rec := serveSession(s, "GET", "/v1/auth/session", cookie, ""); rec.Code != 200 {
		t.Fatal("independent bearer rotation revoked cookie")
	}
	if doReq(t, s.Handler(), "GET", "/v1/containers", "test-token").Code != 401 || doReq(t, s.Handler(), "GET", "/v1/containers", s.cfg.APIToken).Code != 200 {
		t.Fatal("bearer rotation ineffective")
	}
	restarted := newServer(s.cfg, fixtureStore(s), nil, nil, nil)
	if serveSession(restarted, "GET", "/v1/auth/session", cookie, "").Code != 401 {
		t.Fatal("process-local cookie survived server restart")
	}
	fresh := loginNamed(t, restarted, "operator", fixturePassword)
	if err := restarted.accounts.Recover(context.Background(), generatedPassword(t)); err != nil {
		t.Fatal(err)
	}
	if serveSession(restarted, "GET", "/v1/auth/session", fresh, "").Code != 401 {
		t.Fatal("administrator recovery retained browser session")
	}
	if doReq(t, restarted.Handler(), "GET", "/v1/containers", s.cfg.APIToken).Code != 200 {
		t.Fatal("administrator recovery invalidated independent bearer")
	}
}
func TestLoginProtectsOriginAndRejectsTokenExchange(t *testing.T) {
	s := newTestServer(t, "test-token")
	req := httptest.NewRequest("POST", "http://console.example/v1/auth/login", strings.NewReader(`{"token":"test-token"}`))
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 403 || len(rec.Result().Cookies()) != 0 {
		t.Fatal("cross-origin login accepted")
	}
	req = httptest.NewRequest("POST", "http://console.example/v1/auth/login", strings.NewReader(`{"token":"test-token"}`))
	req.Header.Set("Authorization", "Bearer test-token")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code < 400 || len(rec.Result().Cookies()) != 0 {
		t.Fatal("bearer exchanged for cookie")
	}
	body, _ := json.Marshal(map[string]string{"username": "operator", "password": fixturePassword})
	req = httptest.NewRequest("POST", "http://console.example/v1/auth/login", strings.NewReader(string(body)))
	req.Header.Set("X-Forwarded-Proto", "https")
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !rec.Result().Cookies()[0].Secure {
		t.Fatal("proxy HTTPS cookie not secure")
	}
}
func TestAccountCredentialRevocationAndTemporaryPasswordGate(t *testing.T) {
	s := newTestServer(t, "test-token")
	adminCookie := loginSession(t, s.Handler(), "")
	rec := accountRequestTest(s, "POST", "/v1/users", adminCookie, map[string]string{"username": "reader"})
	var issued accounts.PasswordIssue
	if err := json.Unmarshal(rec.Body.Bytes(), &issued); err != nil {
		t.Fatal(err)
	}
	reader, password := issued.User, issued.TemporaryPassword
	if rec.Code != 201 || reader.Admin || !reader.MustChangePassword {
		t.Fatalf("create status or initial password state invalid: %d", rec.Code)
	}
	first := loginNamed(t, s, "reader", password)
	second := loginNamed(t, s, "reader", password)
	if rec := accountRequestTest(s, "PATCH", "/v1/account", first, map[string]string{"username": "not-yet"}); rec.Code != 403 {
		t.Fatal("temporary password allowed normal account changes before personal password setup")
	}
	if rec := doReq(t, s.Handler(), "GET", "/v1/users", "test-token"); strings.Contains(rec.Body.String(), password) || strings.Contains(rec.Body.String(), `"temporaryPassword"`) {
		t.Fatal("account list exposed temporary password")
	}
	for _, path := range []string{"/v1/users", "/v1/containers", "/v1/gateway/config", "/v1/skills", "/v1/github-configs"} {
		if rec := serveSession(s, "GET", path, first, ""); rec.Code != 403 {
			t.Fatalf("ordinary user %s=%d", path, rec.Code)
		}
	}
	if rec := accountRequestTest(s, "POST", "/v1/users", first, map[string]string{"username": "unauthorized", "password": password}); rec.Code != 403 {
		t.Fatal("ordinary user created account")
	}
	next := generatedPassword(t)
	if rec := accountRequestTest(s, "POST", "/v1/account/password", first, map[string]string{"currentPassword": password, "password": password}); rec.Code != 422 {
		t.Fatal("temporary password could be retained as the personal password")
	}
	if rec := accountRequestTest(s, "POST", "/v1/account/password", first, map[string]string{"currentPassword": generatedPassword(t), "password": next}); rec.Code != 403 {
		t.Fatalf("wrong current password must not invalidate authentication: %d", rec.Code)
	}
	for _, c := range []*http.Cookie{first, second} {
		if serveSession(s, "GET", "/v1/auth/session", c, "").Code != 200 {
			t.Fatal("wrong current password invalidated an existing session")
		}
	}
	changeRec := accountRequestTest(s, "POST", "/v1/account/password", first, map[string]string{"currentPassword": password, "password": next})
	if changeRec.Code != 204 {
		t.Fatalf("change=%d %s", changeRec.Code, changeRec.Body.String())
	}
	var renewed *http.Cookie
	for _, c := range changeRec.Result().Cookies() {
		if c.Name == managementSessionCookie {
			renewed = c
			break
		}
	}
	if renewed == nil || renewed.Value == "" || renewed.Value == first.Value || renewed.MaxAge <= 0 || !renewed.HttpOnly || renewed.SameSite != http.SameSiteStrictMode {
		t.Fatalf("password change did not rotate current browser session cookie: %+v", renewed)
	}
	for _, c := range []*http.Cookie{first, second} {
		if serveSession(s, "GET", "/v1/auth/session", c, "").Code != 401 {
			t.Fatal("old user session survived password change")
		}
	}
	if serveSession(s, "GET", "/v1/auth/session", adminCookie, "").Code != 200 {
		t.Fatal("other user revoked")
	}
	// The rotated cookie stays signed in with mustChangePassword=false and unlocks normal routes immediately.
	first = renewed
	if rec := serveSession(s, "GET", "/v1/auth/session", first, ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"mustChangePassword":false`) {
		t.Fatalf("renewed session after password change invalid: %d %s", rec.Code, rec.Body.String())
	}
	if rec := accountRequestTest(s, "PATCH", "/v1/account", first, map[string]string{"username": "reader"}); rec.Code != 200 {
		t.Fatalf("renewed session remained blocked by temporary-password gate: %d %s", rec.Code, rec.Body.String())
	}
	rec = accountRequestTest(s, "POST", "/v1/users/"+reader.ID+"/password", adminCookie, struct{}{})
	var resetResult accounts.PasswordIssue
	if err := json.Unmarshal(rec.Body.Bytes(), &resetResult); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 200 || !resetResult.User.MustChangePassword || resetResult.TemporaryPassword == password || resetResult.TemporaryPassword == next {
		t.Fatal("reset did not issue a new temporary password requiring change")
	}
	reset := resetResult.TemporaryPassword
	if serveSession(s, "GET", "/v1/auth/session", first, "").Code != 401 {
		t.Fatal("reset did not revoke")
	}
	first = loginNamed(t, s, "reader", reset)
	if rec := serveSession(s, "GET", "/v1/auth/session", first, ""); !strings.Contains(rec.Body.String(), `"mustChangePassword":true`) {
		t.Fatal("reset did not persist forced-change state")
	}
	for _, enabled := range []bool{false, true} {
		if rec := accountRequestTest(s, "PATCH", "/v1/users/"+reader.ID, adminCookie, map[string]bool{"enabled": enabled}); rec.Code != 200 {
			t.Fatal("toggle failed")
		}
	}
	if serveSession(s, "GET", "/v1/auth/session", first, "").Code != 401 {
		t.Fatal("re-enable revived cookie")
	}
	admin, err := s.accounts.Administrator(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rec := accountRequestTest(s, "PATCH", "/v1/users/"+admin.ID, adminCookie, map[string]bool{"enabled": false}); rec.Code != 403 {
		t.Fatal("administrator managed via user API")
	}
	nextAdmin := generatedPassword(t)
	adminChange := accountRequestTest(s, "POST", "/v1/account/password", adminCookie, map[string]string{"currentPassword": fixturePassword, "password": nextAdmin})
	if adminChange.Code != 204 {
		t.Fatal("admin password change failed")
	}
	if serveSession(s, "GET", "/v1/auth/session", adminCookie, "").Code != 401 {
		t.Fatal("old admin cookie survived password change")
	}
	if doReq(t, s.Handler(), "GET", "/v1/containers", "test-token").Code != 200 {
		t.Fatal("password change rotated bearer")
	}
	// Bearer password change must never mint a browser session cookie.
	bearerPayload, _ := json.Marshal(map[string]string{"currentPassword": nextAdmin, "password": fixturePassword})
	bearerReq := httptest.NewRequest("POST", "/v1/account/password", strings.NewReader(string(bearerPayload)))
	bearerReq.Header.Set("Authorization", "Bearer test-token")
	bearerReq.Header.Set("Content-Type", "application/json")
	bearerRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(bearerRec, bearerReq)
	if bearerRec.Code != 204 {
		t.Fatalf("bearer password change=%d %s", bearerRec.Code, bearerRec.Body.String())
	}
	for _, c := range bearerRec.Result().Cookies() {
		if c.Name == managementSessionCookie && (c.Value != "" || c.MaxAge > 0) {
			t.Fatalf("bearer password change minted browser cookie: %+v", c)
		}
	}
	// Simulate a bound account losing its role/state outside the exposed management API.
	db, err := sql.Open("sqlite", s.cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, entry := range []struct{ action, actor string }{
		{"account.password_changed", reader.ID},
		{"account.password_reset", admin.ID},
		{"account.disabled", admin.ID},
	} {
		var who, target, detail string
		if err := db.QueryRow(`SELECT who,target,COALESCE(detail_json,'') FROM audit_logs WHERE action=? AND target=?`, entry.action, "account:"+reader.ID).Scan(&who, &target, &detail); err != nil {
			t.Fatal(err)
		}
		if who != entry.actor || target != "account:"+reader.ID || detail != "" {
			t.Fatal("account audit lost stable actor/target or included unnecessary credential detail")
		}
	}
	if _, err := db.Exec(`UPDATE accounts SET enabled=0 WHERE id=?`, admin.ID); err != nil {
		t.Fatal(err)
	}
	if doReq(t, s.Handler(), "GET", "/v1/containers", "test-token").Code != 401 {
		t.Fatal("bearer bypassed current admin state")
	}
	if _, err := db.Exec(`UPDATE accounts SET enabled=1,admin=0 WHERE id=?`, admin.ID); err != nil {
		t.Fatal(err)
	}
	if doReq(t, s.Handler(), "GET", "/v1/containers", "test-token").Code != 401 {
		t.Fatal("bearer bypassed current admin role")
	}
	if _, err := db.Exec(`UPDATE accounts SET admin=1 WHERE id=?`, reader.ID); err != nil {
		t.Fatal(err)
	}
	if doReq(t, s.Handler(), "GET", "/v1/containers", "test-token").Code != 401 {
		t.Fatal("bearer rebound to a different account with administrator role")
	}
}
func TestLoginUniformErrorsAndSourceLimit(t *testing.T) {
	s := newTestServer(t, "test-token")
	admin, err := s.accounts.Administrator(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	password := generatedPassword(t)
	disabled, err := s.accounts.Create(context.Background(), admin.ID, "disabled")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.accounts.SetEnabled(context.Background(), admin.ID, disabled.User.ID, false); err != nil {
		t.Fatal(err)
	}
	for i := range maxLoginAttempts {
		name := []string{"operator", "missing", "disabled"}[i%3]
		rec := accountRequestTest(s, "POST", "/v1/auth/login", nil, map[string]string{"username": name, "password": password})
		if rec.Code != 401 || decodeError(t, rec).Error.Message != "unauthorized" {
			t.Fatalf("nonuniform failure=%d %s", rec.Code, rec.Body.String())
		}
	}
	if rec := accountRequestTest(s, "POST", "/v1/auth/login", nil, map[string]string{"username": "operator", "password": fixturePassword}); rec.Code != 429 {
		t.Fatal("source limit not applied")
	}
	body, _ := json.Marshal(map[string]string{"username": "operator", "password": fixturePassword})
	req := httptest.NewRequest("POST", "http://console.example/v1/auth/login", strings.NewReader(string(body)))
	req.RemoteAddr = "192.0.2.25:4567"
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("one source locked another source: %d", rec.Code)
	}
}
