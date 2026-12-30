package httpapi

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

func TestSandboxCallerAdminLive(t *testing.T) {
	s, other, _, _ := newSandboxHTTPServer(t)
	const base = "/v1/admin/sandbox/callers"
	const path = base + "/batch"
	const caps = "/v1/sandbox/capabilities"
	admin := s.cfg.APIToken
	call := func(method, url, token, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := doSandboxReq(t, s.Handler(), method, url, token, "", body)
		if r.Code != want || (want != 201 && strings.Contains(r.Body.String(), `"token"`)) {
			t.Fatalf("%s %s: status %d want %d or leaked key", method, url, r.Code, want)
		}
		return r
	}
	call("GET", base, other, "", 401)
	call("GET", caps, admin, "", 401)
	u, err := s.accounts.Administrator(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cookie := authenticatedFixtureCookie(t, s, u)
	ordinary := authenticatedFixtureCookie(t, s, createSessionFixtureUser(t, s, t.Context(), "regular"))
	for _, tc := range []struct {
		cookie                *http.Cookie
		method, scope, origin string
		want                  int
	}{
		{ordinary, "GET", "management", "", 403}, {cookie, "GET", "", "", 403}, {cookie, "GET", "management", "", 200}, {cookie, "POST", "management", "https://example.internal", 403},
	} {
		req := sessionRequest(tc.method, base, tc.cookie, tc.origin)
		req.Header.Set("X-AP-Context", tc.scope)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatalf("cookie %s %s: %d", tc.method, tc.scope, w.Code)
		}
	}
	const create = `{"callerId":"batch","maxActive":0,"maxQueued":3,"allowInternet":true}`
	r := call("POST", base, admin, create, 201)
	var issued sandbox.IssuedKey
	if json.Unmarshal(r.Body.Bytes(), &issued) != nil || issued.Caller.Revision != 1 || r.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("invalid issuance")
	}
	key := issued.Token
	if raw, err := base64.RawURLEncoding.DecodeString(key); err != nil || len(raw) < 32 {
		t.Fatal("short credential")
	}
	call("POST", base, admin, create, 409)
	call("PATCH", path, admin, `{"revision":1,"maxActive":2,"gateway":{"models":["*"],"maxRequests":1,"maxConcurrent":1}}`, 400)
	if got := call("GET", caps, key, "", 200).Body.String(); !strings.Contains(got, `"callerMaxActive":0`) || strings.Contains(got, `"internet"`) {
		t.Fatal("partial update or deployment limit bypass")
	}
	createJob := func() int {
		return doSandboxReq(t, s.Handler(), "POST", "/v1/sandboxes", key, "job", `{"template":"ubuntu-node-offline"}`).Code
	}
	if createJob() != 422 {
		t.Fatal("zero quota accepted")
	}
	call("PATCH", path, admin, `{"revision":1,"maxActive":2}`, 200)
	call("POST", path+"/tokens", admin, `{"revision":1}`, 409)
	if createJob() != 202 {
		t.Fatal("new quota not adopted")
	}
	call("GET", "/v1/sandbox/create-keys/job", other, "", 404)
	call("PATCH", path, admin, `{"revision":2,"enabled":false}`, 200)
	call("GET", caps, key, "", 401)
	call("POST", base, admin, create, 409)
	call("GET", caps, other, "", 200)
	call("PATCH", path, admin, `{"revision":3,"enabled":true}`, 200)
	call("GET", caps, key, "", 200)
	digest := sha256.Sum256([]byte(key))
	for _, url := range []string{base, path} {
		body := call("GET", url, admin, "", 200).Body.String()
		if strings.Contains(body, key) || strings.Contains(body, hex.EncodeToString(digest[:])) || strings.Contains(body, "digest") || !strings.Contains(body, issued.KeyID) {
			t.Fatal("invalid key metadata")
		}
	}
	db, err := sql.Open("sqlite", s.cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var matches, leaked int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM sandbox_caller_keys WHERE digest=?),(SELECT count(*) FROM audit_logs WHERE instr(detail_json,?)>0)`, digest[:], key).Scan(&matches, &leaked); err != nil || matches != 1 || leaked != 0 {
		t.Fatalf("credential storage or audit: %v", err)
	}
	r = call("POST", path+"/tokens", admin, `{"revision":4}`, 201)
	var rotated sandbox.IssuedKey
	if json.Unmarshal(r.Body.Bytes(), &rotated) != nil || rotated.Caller.Revision != 5 || rotated.Token == key {
		t.Fatal("invalid second issuance")
	}
	const lookup = "/v1/sandbox/create-keys/job"
	getID := func(token string) string {
		t.Helper()
		var view sandbox.CreateKeyView
		if json.Unmarshal(call("GET", lookup, token, "", 200).Body.Bytes(), &view) != nil || view.Sandbox.ID == "" {
			t.Fatal("missing original sandbox")
		}
		return view.Sandbox.ID
	}
	original := getID(key)
	if getID(rotated.Token) != original {
		t.Fatal("second key changed ownership")
	}
	call("DELETE", path+"/tokens/"+issued.KeyID+"?revision=5", admin, "", 200)
	call("GET", caps, key, "", 401)
	if getID(rotated.Token) != original {
		t.Fatal("lost original sandbox after rotation")
	}
	call("DELETE", path+"/tokens/"+rotated.KeyID+"?revision=6", admin, "", 200)
	call("GET", caps, rotated.Token, "", 401)
	call("POST", base, admin, create, 409)
}
