package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/environment"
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
	makeUser := func(name string) (accounts.User, *http.Cookie) {
		issued, err := s.accounts.Create(ctx, admin.ID, name)
		if err != nil {
			t.Fatal(err)
		}
		password := rand.Text()
		if err := s.accounts.ChangePassword(ctx, issued.User.ID, issued.TemporaryPassword, password); err != nil {
			t.Fatal(err)
		}
		return issued.User, loginNamed(t, s, name, password)
	}
	a, ac := makeUser("alice")
	b, bc := makeUser("bob")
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
	for _, suffix := range []string{"runtime-update-check", "runtime-update-status"} {
		if rec := serveSession(s, "GET", "/v1/containers/b/"+suffix, ac, ""); rec.Code != 404 {
			t.Fatalf("foreign update query reached business handler: %s %d", suffix, rec.Code)
		}
	}
	adminCookie := loginSession(t, s.Handler(), "")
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
