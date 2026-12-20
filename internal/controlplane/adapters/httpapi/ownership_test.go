package httpapi

import (
	"context"
	"encoding/json"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPersonalAndExplicitManagementAuthorization(t *testing.T) {
	s := newTestServer(t, "test-token")
	ctx := context.Background()
	admin, err := s.accounts.Administrator(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a := createSessionFixtureUser(t, s, ctx, "alice")
	b := createSessionFixtureUser(t, s, ctx, "bob")
	ac, bc := authenticatedFixtureCookie(t, s, a), authenticatedFixtureCookie(t, s, b)
	for _, fixture := range []struct {
		user   accounts.User
		cookie *http.Cookie
		id     string
	}{{a, ac, "a"}, {b, bc, "b"}} {
		body := `{"id":"` + fixture.id + `","framework":"codex","name":"same","data":{"entries":[{"displayName":"Model","model":"model","contextWindow":123,"reasoningLevels":["low"]}]}}`
		if rec := accountRequestTest(s, "POST", "/v1/catalog/profiles", fixture.cookie, json.RawMessage(body)); rec.Code != 201 {
			t.Fatalf("personal source create: %d", rec.Code)
		}
		if err := fixtureStore(s).RegisterEnvironment(ctx, &environment.Container{ID: fixture.id, Name: fixture.id, Framework: "codex", Status: "running", OwnerUserID: fixture.user.ID}); err != nil {
			t.Fatal(err)
		}
	}
	if rec := serveSession(s, "GET", "/v1/containers", ac, ""); rec.Code != 200 || strings.Contains(rec.Body.String(), `"id":"b"`) || !strings.Contains(rec.Body.String(), `"id":"a"`) {
		t.Fatal("personal worker list crossed ownership")
	}
	reader := &fakeLogReader{body: "private log"}
	s.logReader = reader
	if rec := serveSession(s, "GET", "/v1/containers/b/logs", ac, ""); rec.Code != 404 || reader.deployment != "" {
		t.Fatal("foreign log read reached stream adapter")
	}
	if rec := serveSession(s, "GET", "/v1/catalog/profiles/b", ac, ""); rec.Code != 404 {
		t.Fatal("foreign source visible by ID")
	}
	if rec := accountRequestTest(s, "POST", "/v1/containers/b/release", ac, struct{}{}); rec.Code != 404 {
		t.Fatal("foreign lifecycle operation passed authorization")
	}
	adminCookie := authenticatedFixtureCookie(t, s, admin)
	for _, cookie := range []*http.Cookie{ac, adminCookie} {
		for _, suffix := range []string{"runtime-update-check", "runtime-update-status"} {
			if rec := serveSession(s, "GET", "/v1/containers/b/"+suffix, cookie, ""); rec.Code != 404 {
				t.Fatalf("foreign runtime facts visible: %s %d", suffix, rec.Code)
			}
		}
		if rec := accountRequestTest(s, "POST", "/v1/containers/b/runtime-update", cookie, map[string]string{"mode": "force"}); rec.Code != 404 {
			t.Fatalf("foreign force reached admission: %d", rec.Code)
		}
	}
	if rec := serveSession(s, "GET", "/v1/containers/b", adminCookie, ""); rec.Code != 404 {
		t.Fatal("admin personal view implicitly managed another owner")
	}
	request := func(path string, cookie *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.AddCookie(cookie)
		req.Header.Set("X-AP-Context", "management")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := request("/v1/containers/b", adminCookie); rec.Code != 200 {
		t.Fatalf("explicit maintenance rejected: %d", rec.Code)
	}
	if rec := request("/v1/catalog/profiles?workerId=b", adminCookie); rec.Code != 200 || strings.Contains(rec.Body.String(), `"id":"a"`) || !strings.Contains(rec.Body.String(), `"id":"b"`) {
		t.Fatal("maintenance candidates came from operator instead of target owner")
	}
	if rec := request("/v1/containers/b", ac); rec.Code != 403 {
		t.Fatal("ordinary user selected management context")
	}
	if rec := serveSession(s, "GET", "/v1/gateway/config", bc, ""); rec.Code != 403 {
		t.Fatal("private access opened global gateway administration")
	}
}
