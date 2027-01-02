package httpapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/config"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

func TestSandboxAssetsAdminLifecycleValidationAndRestart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sandbox-assets.db")
	adminToken := genTestBearer(t)
	callerToken := genTestBearer(t)

	newServerOnDB := func() *Server {
		t.Helper()
		store, err := sqlite.Open(t.Context(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		srv := newTestServerWithStore(t, adminToken, store, dbPath)
		srv.cfg.SandboxEnabled = true
		srv.cfg.SandboxGlobalMaxActive = 4
		srv.cfg.SandboxGlobalMaxQueued = 8
		svc, err := sandbox.New(store, noopSandboxRuntime{}, sandbox.Options{
			GlobalMaxActive: 4,
			GlobalMaxQueued: 8,
		})
		if err != nil {
			t.Fatal(err)
		}
		srv.sandboxes = svc
		return srv
	}

	s := newServerOnDB()
	seedHTTPCallers(t, s, []sandbox.CallerSeed{{
		CallerPolicy: sandbox.CallerPolicy{CallerID: "caller-a", MaxActive: 2, MaxQueued: 4},
		Digests:      [][32]byte{sha256.Sum256([]byte(callerToken))},
	}})

	const (
		adminTemplates = "/v1/admin/sandbox/templates"
		adminDaemon    = "/v1/admin/sandbox/daemon"
		imgV1          = "registry.example.internal/sandbox/app@sha256:1111111111111111111111111111111111111111111111111111111111111111"
		imgV2          = "registry.example.internal/sandbox/app@sha256:3333333333333333333333333333333333333333333333333333333333333333"
		daemonV1       = "registry.example.internal/ap/ap-sandbox-daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222"
		daemonV2       = "registry.example.internal/ap/ap-sandbox-daemon@sha256:4444444444444444444444444444444444444444444444444444444444444444"
	)

	// 1. Auth boundaries: Caller cannot manage; management context + same-origin enforced; no physical DELETE.
	for _, path := range []string{adminTemplates, adminDaemon} {
		if rec := doSandboxReq(t, s.Handler(), http.MethodGet, path, callerToken, "", ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("caller accessed %s: %d", path, rec.Code)
		}
	}
	adminUser, err := s.accounts.Administrator(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	adminCookie := authenticatedFixtureCookie(t, s, adminUser)
	ordinaryCookie := authenticatedFixtureCookie(t, s, createSessionFixtureUser(t, s, t.Context(), "ordinary-assets"))
	for _, tc := range []struct {
		cookie                *http.Cookie
		method, path, ctxHdr  string
		origin                string
		want                  int
	}{
		{ordinaryCookie, http.MethodGet, adminTemplates, "management", "", http.StatusForbidden},
		{adminCookie, http.MethodGet, adminDaemon, "", "", http.StatusForbidden},
		{adminCookie, http.MethodGet, adminDaemon, "management", "", http.StatusOK},
		{adminCookie, http.MethodPut, adminDaemon, "management", "https://evil.example.internal", http.StatusForbidden},
	} {
		req := sessionRequest(tc.method, tc.path, tc.cookie, tc.origin)
		req.Header.Set("X-AP-Context", tc.ctxHdr)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatalf("cookie %s %s: got %d want %d", tc.method, tc.path, w.Code, tc.want)
		}
	}
	for _, path := range []string{adminTemplates + "/alpha", adminDaemon} {
		if rec := doSandboxReq(t, s.Handler(), http.MethodDelete, path, adminToken, "", ""); rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("DELETE %s got %d, want 405", path, rec.Code)
		}
	}

	// 2. Empty DB starts cleanly: unregistered daemon returns revision=0/null; caller list, detail & create all return 503 SANDBOX_UNAVAILABLE.
	recDaemon := doSandboxReq(t, s.Handler(), http.MethodGet, adminDaemon, adminToken, "", "")
	if recDaemon.Code != http.StatusOK || recDaemon.Header().Get("Cache-Control") != "no-store" || strings.TrimSpace(recDaemon.Body.String()) != `{"imageDigest":null,"revision":0}` {
		t.Fatalf("initial daemon GET: %d %s", recDaemon.Code, recDaemon.Body.String())
	}
	if rec := doSandboxReq(t, s.Handler(), http.MethodGet, "/v1/sandbox/templates", callerToken, "", ""); rec.Code != http.StatusServiceUnavailable || decodeError(t, rec).Error.Code != "SANDBOX_UNAVAILABLE" {
		t.Fatalf("unregistered daemon template list: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doSandboxReq(t, s.Handler(), http.MethodGet, "/v1/sandbox/templates/alpha", callerToken, "", ""); rec.Code != http.StatusServiceUnavailable || decodeError(t, rec).Error.Code != "SANDBOX_UNAVAILABLE" {
		t.Fatalf("unregistered daemon template detail: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doSandboxReq(t, s.Handler(), http.MethodPost, "/v1/sandboxes", callerToken, "ck-empty", `{"template":"alpha"}`); rec.Code != http.StatusServiceUnavailable || decodeError(t, rec).Error.Code != "SANDBOX_UNAVAILABLE" {
		t.Fatalf("unregistered daemon create: %d %s", rec.Code, rec.Body.String())
	}

	// 3. Create template with minimal required fields before daemon registration; caller list/detail/create still return 503.
	createRec := doSandboxReq(t, s.Handler(), http.MethodPost, adminTemplates, adminToken, "",
		`{"name":"alpha","imageDigest":"`+imgV1+`","uid":1000,"gid":1000}`)
	if createRec.Code != http.StatusCreated || createRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create alpha: %d %s", createRec.Code, createRec.Body.String())
	}
	var alpha sandbox.ManagedTemplate
	if err := json.Unmarshal(createRec.Body.Bytes(), &alpha); err != nil {
		t.Fatal(err)
	}
	if alpha.Revision != 1 || !alpha.Enabled || alpha.Platform != sandbox.PlatformLinuxAMD64 || alpha.DefaultWorkdir != "/work" || alpha.DefaultNetwork != sandbox.NetworkNone || alpha.ResourceProfile != sandbox.ResourceProfileStandard || len(alpha.DefaultEnv) != 0 {
		t.Fatalf("unexpected defaults on create: %+v", alpha)
	}
	if rec := doSandboxReq(t, s.Handler(), http.MethodGet, "/v1/sandbox/templates", callerToken, "", ""); rec.Code != http.StatusServiceUnavailable || decodeError(t, rec).Error.Code != "SANDBOX_UNAVAILABLE" {
		t.Fatalf("caller list without daemon got %d, want 503: %s", rec.Code, rec.Body.String())
	}
	if rec := doSandboxReq(t, s.Handler(), http.MethodGet, "/v1/sandbox/templates/alpha", callerToken, "", ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("caller detail without daemon got %d, want 503", rec.Code)
	}
	if rec := doSandboxReq(t, s.Handler(), http.MethodPost, "/v1/sandboxes", callerToken, "ck-no-daemon", `{"template":"alpha"}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("caller create without daemon got %d, want 503", rec.Code)
	}

	// Duplicate template name -> 409 CONFLICT.
	if rec := doSandboxReq(t, s.Handler(), http.MethodPost, adminTemplates, adminToken, "",
		`{"name":"alpha","imageDigest":"`+imgV1+`","uid":1000,"gid":1000}`); rec.Code != http.StatusConflict || decodeError(t, rec).Error.Code != "CONFLICT" {
		t.Fatalf("duplicate create got %d %s", rec.Code, rec.Body.String())
	}

	// 4. Register daemon (revision=0) and test stale/invalid daemon updates.
	if rec := doSandboxReq(t, s.Handler(), http.MethodPut, adminDaemon, adminToken, "",
		`{"imageDigest":"`+daemonV1+`","revision":1}`); rec.Code != http.StatusConflict || decodeError(t, rec).Error.Code != "CONFLICT" {
		t.Fatalf("initial daemon PUT with revision=1 got %d %s", rec.Code, rec.Body.String())
	}
	putD1 := doSandboxReq(t, s.Handler(), http.MethodPut, adminDaemon, adminToken, "",
		`{"imageDigest":"`+daemonV1+`","revision":0}`)
	if putD1.Code != http.StatusOK || !strings.Contains(putD1.Body.String(), `"revision":1`) {
		t.Fatalf("initial daemon PUT: %d %s", putD1.Code, putD1.Body.String())
	}
	if rec := doSandboxReq(t, s.Handler(), http.MethodPut, adminDaemon, adminToken, "",
		`{"imageDigest":"`+daemonV2+`","revision":0}`); rec.Code != http.StatusConflict {
		t.Fatalf("stale daemon PUT revision=0 got %d", rec.Code)
	}
	for _, badDaemon := range []string{
		`{"imageDigest":"registry.example.internal/ap/daemon:v1","revision":1}`,
		`{"imageDigest":"` + daemonV2 + `"}`,
		`{"imageDigest":"` + daemonV2 + `","revision":-1}`,
		`{"imageDigest":"` + daemonV2 + `","revision":1,"extra":true}`,
	} {
		if rec := doSandboxReq(t, s.Handler(), http.MethodPut, adminDaemon, adminToken, "", badDaemon); rec.Code != http.StatusBadRequest {
			t.Fatalf("bad daemon PUT %s got %d, want 400", badDaemon, rec.Code)
		}
	}

	// 5. Invalid template POST/PATCH rejected with 400 and leave stored template unchanged.
	for _, badCreate := range []string{
		`{"name":"BadName","imageDigest":"` + imgV1 + `","uid":1000,"gid":1000}`,
		`{"name":"t-tag","imageDigest":"registry.example.internal/sandbox/app:latest","uid":1000,"gid":1000}`,
		`{"name":"t-short","imageDigest":"ubuntu@sha256:1111111111111111111111111111111111111111111111111111111111111111","uid":1000,"gid":1000}`,
		`{"name":"t-root","imageDigest":"` + imgV1 + `","uid":0,"gid":1000}`,
		`{"name":"t-arch","platform":"linux/arm64","imageDigest":"` + imgV1 + `","uid":1000,"gid":1000}`,
		`{"name":"t-wd","imageDigest":"` + imgV1 + `","uid":1000,"gid":1000,"defaultWorkdir":"/work/outputs"}`,
		`{"name":"t-wd-inputs","imageDigest":"` + imgV1 + `","uid":1000,"gid":1000,"defaultWorkdir":"/work/inputs"}`,
		`{"name":"t-wd-staging","imageDigest":"` + imgV1 + `","uid":1000,"gid":1000,"defaultWorkdir":"/work/.staging"}`,
		`{"name":"t-wd-work-slash","imageDigest":"` + imgV1 + `","uid":1000,"gid":1000,"defaultWorkdir":"/work/"}`,
		`{"name":"t-wd-slash","imageDigest":"` + imgV1 + `","uid":1000,"gid":1000,"defaultWorkdir":"/work/workspace/"}`,
		`{"name":"t-net","imageDigest":"` + imgV1 + `","uid":1000,"gid":1000,"defaultNetwork":"public"}`,
		`{"name":"t-prof","imageDigest":"` + imgV1 + `","uid":1000,"gid":1000,"resourceProfile":"large"}`,
		`{"name":"t-env-ap","imageDigest":"` + imgV1 + `","uid":1000,"gid":1000,"defaultEnv":{"AP_TOKEN":"x"}}`,
		`{"name":"t-env-secret","imageDigest":"` + imgV1 + `","uid":1000,"gid":1000,"defaultEnv":{"API_KEY":"x"}}`,
		`{"name":"t-env-cred","imageDigest":"` + imgV1 + `","uid":1000,"gid":1000,"defaultEnv":{"MY_VAR":"sk-1234567890"}}`,
		`{"name":"t-override","imageDigest":"` + imgV1 + `","daemonImageDigest":"` + daemonV1 + `","uid":1000,"gid":1000}`,
	} {
		if rec := doSandboxReq(t, s.Handler(), http.MethodPost, adminTemplates, adminToken, "", badCreate); rec.Code != http.StatusBadRequest {
			t.Fatalf("bad template POST %s got %d, want 400", badCreate, rec.Code)
		}
	}
	for _, badPatch := range []string{
		`{"revision":1}`,
		`{"revision":1,"name":"renamed"}`,
		`{"revision":1,"uid":0}`,
		`{"revision":1,"defaultEnv":{"HOME":"/tmp"}}`,
		`{"revision":1,"defaultEnv":null}`,
	} {
		if rec := doSandboxReq(t, s.Handler(), http.MethodPatch, adminTemplates+"/alpha", adminToken, "", badPatch); rec.Code != http.StatusBadRequest {
			t.Fatalf("bad template PATCH %s got %d, want 400", badPatch, rec.Code)
		}
	}

	// Verify alpha is completely untouched after rejected writes.
	getAlpha := doSandboxReq(t, s.Handler(), http.MethodGet, adminTemplates+"/alpha", adminToken, "", "")
	if getAlpha.Code != http.StatusOK || !strings.Contains(getAlpha.Body.String(), `"revision":1`) || !strings.Contains(getAlpha.Body.String(), imgV1) {
		t.Fatalf("alpha mutated by rejected writes: %d %s", getAlpha.Code, getAlpha.Body.String())
	}

	// 6. Valid PATCH updates fields, replaces defaultEnv wholesale, clears with {}, and rejects stale revision.
	patch1 := doSandboxReq(t, s.Handler(), http.MethodPatch, adminTemplates+"/alpha", adminToken, "",
		`{"revision":1,"imageDigest":"`+imgV2+`","defaultEnv":{"LANG":"C.UTF-8","FOO":"1"}}`)
	if patch1.Code != http.StatusOK || !strings.Contains(patch1.Body.String(), `"revision":2`) || !strings.Contains(patch1.Body.String(), `"FOO":"1"`) {
		t.Fatalf("patch1: %d %s", patch1.Code, patch1.Body.String())
	}
	if rec := doSandboxReq(t, s.Handler(), http.MethodPatch, adminTemplates+"/alpha", adminToken, "",
		`{"revision":1,"uid":2000}`); rec.Code != http.StatusConflict || decodeError(t, rec).Error.Code != "CONFLICT" {
		t.Fatalf("stale patch got %d %s", rec.Code, rec.Body.String())
	}
	patch2 := doSandboxReq(t, s.Handler(), http.MethodPatch, adminTemplates+"/alpha", adminToken, "",
		`{"revision":2,"defaultEnv":{}}`)
	if patch2.Code != http.StatusOK || !strings.Contains(patch2.Body.String(), `"defaultEnv":{}`) || !strings.Contains(patch2.Body.String(), imgV2) {
		t.Fatalf("patch2 clear env: %d %s", patch2.Code, patch2.Body.String())
	}

	// 7. Create second template "beta" and verify Caller template list sorting + assembled daemonImageDigest.
	if rec := doSandboxReq(t, s.Handler(), http.MethodPost, adminTemplates, adminToken, "",
		`{"name":"beta","imageDigest":"`+imgV1+`","uid":1001,"gid":1001,"defaultWorkdir":"/work/workspace/sub"}`); rec.Code != http.StatusCreated {
		t.Fatalf("create beta: %d %s", rec.Code, rec.Body.String())
	}
	callerListRec := doSandboxReq(t, s.Handler(), http.MethodGet, "/v1/sandbox/templates", callerToken, "", "")
	if callerListRec.Code != http.StatusOK {
		t.Fatalf("caller template list: %d %s", callerListRec.Code, callerListRec.Body.String())
	}
	var listBody struct {
		Items []sandbox.TemplateSpec `json:"items"`
	}
	if err := json.Unmarshal(callerListRec.Body.Bytes(), &listBody); err != nil || len(listBody.Items) != 2 || listBody.Items[0].Name != "alpha" || listBody.Items[1].Name != "beta" || listBody.Items[0].DaemonImageDigest != daemonV1 || listBody.Items[1].DaemonImageDigest != daemonV1 {
		t.Fatalf("unexpected caller template list: %+v err=%v", listBody.Items, err)
	}

	// 8. Disable alpha & beta: once daemon IS registered with 0 enabled templates, caller list returns 200 {"items":[]}.
	if rec := doSandboxReq(t, s.Handler(), http.MethodPatch, adminTemplates+"/alpha", adminToken, "", `{"revision":3,"enabled":false}`); rec.Code != http.StatusOK {
		t.Fatalf("disable alpha: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doSandboxReq(t, s.Handler(), http.MethodGet, "/v1/sandbox/templates/alpha", callerToken, "", ""); rec.Code != http.StatusNotFound || decodeError(t, rec).Error.Code != "SANDBOX_NOT_FOUND" {
		t.Fatalf("disabled template detail: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doSandboxReq(t, s.Handler(), http.MethodPost, "/v1/sandboxes", callerToken, "ck-disabled", `{"template":"alpha"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("disabled template create: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doSandboxReq(t, s.Handler(), http.MethodPatch, adminTemplates+"/beta", adminToken, "", `{"revision":1,"enabled":false}`); rec.Code != http.StatusOK {
		t.Fatalf("disable beta: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doSandboxReq(t, s.Handler(), http.MethodGet, "/v1/sandbox/templates", callerToken, "", ""); rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"items":[]}` {
		t.Fatalf("registered daemon with 0 enabled templates must return 200 empty list: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doSandboxReq(t, s.Handler(), http.MethodPatch, adminTemplates+"/beta", adminToken, "", `{"revision":2,"enabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("re-enable beta: %d %s", rec.Code, rec.Body.String())
	}

	// 9. Restart CP on the same SQLite DB and verify both daemon and templates persist.
	restarted := newServerOnDB()
	if rec := doSandboxReq(t, restarted.Handler(), http.MethodGet, adminDaemon, adminToken, "", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), daemonV1) || !strings.Contains(rec.Body.String(), `"revision":1`) {
		t.Fatalf("daemon not persisted across restart: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doSandboxReq(t, restarted.Handler(), http.MethodGet, adminTemplates, adminToken, "", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"alpha"`) || !strings.Contains(rec.Body.String(), `"beta"`) {
		t.Fatalf("templates not persisted across restart: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doSandboxReq(t, restarted.Handler(), http.MethodGet, "/v1/sandbox/templates", callerToken, "", ""); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"alpha"`) || !strings.Contains(rec.Body.String(), `"beta"`) {
		t.Fatalf("caller template visibility after restart: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSandboxInvalidStoredAssetsRepairAndRedaction(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sandbox-repair.db")
	store, err := sqlite.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	adminToken := genTestBearer(t)
	callerToken := genTestBearer(t)
	srv := newTestServerWithStore(t, adminToken, store, dbPath)
	srv.cfg.SandboxEnabled = true
	srv.cfg.SandboxGlobalMaxActive = 4
	srv.cfg.SandboxGlobalMaxQueued = 8
	seedHTTPCallers(t, srv, []sandbox.CallerSeed{{
		CallerPolicy: sandbox.CallerPolicy{CallerID: "caller-a", MaxActive: 2, MaxQueued: 4},
		Digests:      [][32]byte{sha256.Sum256([]byte(callerToken))},
	}})
	svc, err := sandbox.New(store, noopSandboxRuntime{}, sandbox.Options{GlobalMaxActive: 4, GlobalMaxQueued: 8})
	if err != nil {
		t.Fatal(err)
	}
	srv.sandboxes = svc

	const (
		validImg    = "registry.example.internal/sandbox/app@sha256:1111111111111111111111111111111111111111111111111111111111111111"
		validDaemon = "registry.example.internal/ap/ap-sandbox-daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222"
		badSecret   = "sk-legacy-secret-must-never-echo"
		badDaemon   = "registry.example.internal/ap/ap-sandbox-daemon:legacy-tag"
	)

	// Seed a valid daemon + a stored template row that violates current rules (sensitive defaultEnv, revision=5).
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	if _, err := rawDB.Exec(`INSERT INTO sandbox_daemon (singleton, revision, image_digest) VALUES (1, 1, ?)`, validDaemon); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(
		`INSERT INTO sandbox_templates (name, revision, enabled, platform, image_digest, uid, gid, default_workdir, default_network, resource_profile, default_env_json)
		 VALUES ('legacy-bad', 5, 1, 'linux/amd64', ?, 1000, 1000, '/work', 'none', 'standard', ?)`,
		validImg, `{"API_KEY":"`+badSecret+`"}`,
	); err != nil {
		t.Fatal(err)
	}

	// 1. Admin GET list & detail must NOT return 400 or fake 200 {}, must return 500 INTERNAL with safe name+revision locator and ZERO secret echo.
	for _, url := range []string{"/v1/admin/sandbox/templates", "/v1/admin/sandbox/templates/legacy-bad"} {
		rec := doSandboxReq(t, srv.Handler(), http.MethodGet, url, adminToken, "", "")
		body := decodeError(t, rec)
		raw := rec.Body.String()
		if rec.Code != http.StatusInternalServerError || body.Error.Code != "INTERNAL" {
			t.Fatalf("admin GET %s on bad stored template: got %d %+v, want 500 INTERNAL", url, rec.Code, body.Error)
		}
		if !strings.Contains(body.Error.Message, "legacy-bad") || !strings.Contains(body.Error.Message, "revision=5") {
			t.Fatalf("admin GET %s missing safe repair locator: %s", url, body.Error.Message)
		}
		if strings.Contains(raw, badSecret) || strings.Contains(raw, "API_KEY") || strings.Contains(raw, `"defaultEnv":{}`) {
			t.Fatalf("admin GET %s leaked secret or fabricated empty env: %s", url, raw)
		}
	}

	// 2. Ordinary Caller endpoints reject bad stored asset with opaque 503 SANDBOX_UNAVAILABLE (no repair locator or secret).
	for _, tc := range []struct{ method, url, key, body string }{
		{http.MethodGet, "/v1/sandbox/templates", "", ""},
		{http.MethodGet, "/v1/sandbox/templates/legacy-bad", "", ""},
		{http.MethodPost, "/v1/sandboxes", "ck-bad-tmpl", `{"template":"legacy-bad"}`},
	} {
		rec := doSandboxReq(t, srv.Handler(), tc.method, tc.url, callerToken, tc.key, tc.body)
		errBody := decodeError(t, rec)
		raw := rec.Body.String()
		if rec.Code != http.StatusServiceUnavailable || errBody.Error.Code != "SANDBOX_UNAVAILABLE" {
			t.Fatalf("caller %s %s on bad template: got %d %+v, want 503 SANDBOX_UNAVAILABLE", tc.method, tc.url, rec.Code, errBody.Error)
		}
		if strings.Contains(raw, "legacy-bad") || strings.Contains(raw, "revision") || strings.Contains(raw, badSecret) || strings.Contains(raw, "API_KEY") {
			t.Fatalf("caller %s %s leaked troubleshooting or secret info: %s", tc.method, tc.url, raw)
		}
	}

	// 3. Stale revision PATCH still returns 409 CONFLICT; disable-only PATCH leaving bad defaultEnv fails 400 without echoing secret.
	if rec := doSandboxReq(t, srv.Handler(), http.MethodPatch, "/v1/admin/sandbox/templates/legacy-bad", adminToken, "",
		`{"revision":4,"defaultEnv":{}}`); rec.Code != http.StatusConflict || decodeError(t, rec).Error.Code != "CONFLICT" {
		t.Fatalf("stale repair PATCH got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doSandboxReq(t, srv.Handler(), http.MethodPatch, "/v1/admin/sandbox/templates/legacy-bad", adminToken, "",
		`{"revision":5,"enabled":false}`); rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), badSecret) || strings.Contains(rec.Body.String(), "API_KEY") {
		t.Fatalf("disable-only PATCH with bad env must fail 400 without echoing secret: %d %s", rec.Code, rec.Body.String())
	}

	// 4. Repairing defaultEnv while simultaneously disabling succeeds (revision 5 -> 6), then re-enabling makes it usable again.
	repaired := doSandboxReq(t, srv.Handler(), http.MethodPatch, "/v1/admin/sandbox/templates/legacy-bad", adminToken, "",
		`{"revision":5,"defaultEnv":{"LANG":"C.UTF-8"},"enabled":false}`)
	if repaired.Code != http.StatusOK || !strings.Contains(repaired.Body.String(), `"revision":6`) || !strings.Contains(repaired.Body.String(), `"enabled":false`) {
		t.Fatalf("repair+disable PATCH failed: %d %s", repaired.Code, repaired.Body.String())
	}
	if rec := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/admin/sandbox/templates/legacy-bad", adminToken, "", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"LANG":"C.UTF-8"`) {
		t.Fatalf("repaired template GET failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doSandboxReq(t, srv.Handler(), http.MethodPatch, "/v1/admin/sandbox/templates/legacy-bad", adminToken, "",
		`{"revision":6,"enabled":true}`); rec.Code != http.StatusOK {
		t.Fatalf("re-enable repaired template failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandbox/templates/legacy-bad", callerToken, "", ""); rec.Code != http.StatusOK {
		t.Fatalf("caller GET after template repair failed: %d %s", rec.Code, rec.Body.String())
	}

	// 4b. Stored JSON literal null and null-valued defaultEnv entries must NOT be silently coerced to {} or "".
	for _, tc := range []struct {
		name         string
		rawEnv       string
		rev          int
		repairPatch  string
		wantEnvToken string
	}{
		{
			name:         "json-null",
			rawEnv:       `null`,
			rev:          7,
			repairPatch:  `{"revision":7,"defaultEnv":{"EMPTY":""},"enabled":false}`,
			wantEnvToken: `"EMPTY":""`,
		},
		{
			name:         "null-entry-value",
			rawEnv:       `{"LANG":null}`,
			rev:          8,
			repairPatch:  `{"revision":8,"defaultEnv":{},"enabled":true}`,
			wantEnvToken: `"defaultEnv":{}`,
		},
	} {
		if _, err := rawDB.Exec(`UPDATE sandbox_templates SET revision = ?, enabled = 1, default_env_json = ? WHERE name = 'legacy-bad'`, tc.rev, tc.rawEnv); err != nil {
			t.Fatalf("%s seed: %v", tc.name, err)
		}
		wantRev := fmt.Sprintf("revision=%d", tc.rev)
		for _, url := range []string{"/v1/admin/sandbox/templates", "/v1/admin/sandbox/templates/legacy-bad"} {
			rec := doSandboxReq(t, srv.Handler(), http.MethodGet, url, adminToken, "", "")
			errBody := decodeError(t, rec)
			if rec.Code != http.StatusInternalServerError || errBody.Error.Code != "INTERNAL" ||
				!strings.Contains(errBody.Error.Message, "legacy-bad") || !strings.Contains(errBody.Error.Message, wantRev) {
				t.Fatalf("%s admin GET %s: got %d %s", tc.name, url, rec.Code, rec.Body.String())
			}
		}
		for _, url := range []string{"/v1/sandbox/templates", "/v1/sandbox/templates/legacy-bad"} {
			if rec := doSandboxReq(t, srv.Handler(), http.MethodGet, url, callerToken, "", ""); rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s caller GET %s: got %d %s, want 503", tc.name, url, rec.Code, rec.Body.String())
			}
		}
		if rec := doSandboxReq(t, srv.Handler(), http.MethodPatch, "/v1/admin/sandbox/templates/legacy-bad", adminToken, "",
			fmt.Sprintf(`{"revision":%d,"enabled":false}`, tc.rev)); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s disable-only PATCH must fail 400: got %d %s", tc.name, rec.Code, rec.Body.String())
		}
		if rec := doSandboxReq(t, srv.Handler(), http.MethodPatch, "/v1/admin/sandbox/templates/legacy-bad", adminToken, "", tc.repairPatch); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tc.wantEnvToken) {
			t.Fatalf("%s repair PATCH failed: got %d %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 5. Daemon repair path: corrupt stored daemon digest (revision=3) -> admin GET returns 500 with safe revision=3 locator,
	//    caller endpoints return opaque 503, stale PUT returns 409, valid PUT repairs and restores caller access.
	if _, err := rawDB.Exec(`UPDATE sandbox_daemon SET revision = 3, image_digest = ? WHERE singleton = 1`, badDaemon); err != nil {
		t.Fatal(err)
	}
	recBadDaemon := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/admin/sandbox/daemon", adminToken, "", "")
	errBadDaemon := decodeError(t, recBadDaemon)
	if recBadDaemon.Code != http.StatusInternalServerError || errBadDaemon.Error.Code != "INTERNAL" ||
		!strings.Contains(errBadDaemon.Error.Message, "revision=3") || strings.Contains(recBadDaemon.Body.String(), badDaemon) {
		t.Fatalf("admin GET bad daemon: got %d %s", recBadDaemon.Code, recBadDaemon.Body.String())
	}
	if rec := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandbox/templates", callerToken, "", ""); rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "revision") || strings.Contains(rec.Body.String(), badDaemon) {
		t.Fatalf("caller GET templates with bad daemon: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doSandboxReq(t, srv.Handler(), http.MethodPut, "/v1/admin/sandbox/daemon", adminToken, "",
		`{"imageDigest":"`+validDaemon+`","revision":2}`); rec.Code != http.StatusConflict {
		t.Fatalf("stale daemon repair PUT got %d, want 409", rec.Code)
	}
	if rec := doSandboxReq(t, srv.Handler(), http.MethodPut, "/v1/admin/sandbox/daemon", adminToken, "",
		`{"imageDigest":"`+validDaemon+`","revision":3}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"revision":4`) {
		t.Fatalf("daemon repair PUT failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandbox/templates", callerToken, "", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"legacy-bad"`) {
		t.Fatalf("caller GET templates after daemon repair failed: %d %s", rec.Code, rec.Body.String())
	}
}

type countingGateway struct {
	calls int
}

func (g *countingGateway) ExecutionInstance(context.Context) (string, error) {
	g.calls++
	return "gw-inst", nil
}
func (g *countingGateway) RegisterSandboxAuthorization(context.Context, string, sandbox.GatewayAuthorization) sandbox.GatewayRegisterOutcome {
	g.calls++
	return sandbox.GatewayRegisterOutcome{Outcome: sandbox.OpSucceeded, InstanceID: "gw-inst"}
}
func (g *countingGateway) RevokeSandboxAuthorization(context.Context, string) sandbox.GatewayRevokeOutcome {
	g.calls++
	return sandbox.GatewayRevokeOutcome{Outcome: sandbox.OpSucceeded}
}

func TestSandboxCapabilitiesGatewayProjectionAndIsolation(t *testing.T) {
	srv := newTestServer(t, genTestBearer(t))
	tokA := genTestBearer(t)
	tokB := genTestBearer(t)
	srv.cfg.SandboxEnabled = true
	srv.cfg.SandboxGlobalMaxActive = 4
	srv.cfg.SandboxGlobalMaxQueued = 8
	srv.cfg.SandboxGatewayClusterIP = "203.0.113.82"
	seedHTTPCallers(t, srv, []sandbox.CallerSeed{
		{
			CallerPolicy: sandbox.CallerPolicy{
				CallerID: "caller-a", MaxActive: 2, MaxQueued: 4,
				Gateway: &sandbox.CallerGatewayPolicy{Models: []string{"gpt-5.4", "claude-sonnet-4-5"}, MaxRequests: 100, MaxConcurrent: 2},
			},
			Digests: [][32]byte{sha256.Sum256([]byte(tokA))},
		},
		{
			CallerPolicy: sandbox.CallerPolicy{CallerID: "caller-b", MaxActive: 2, MaxQueued: 4},
			Digests:      [][32]byte{sha256.Sum256([]byte(tokB))},
		},
	})
	gw := &countingGateway{}
	svcEnabled, err := sandbox.New(fixtureStore(srv), noopSandboxRuntime{}, sandbox.Options{
		GlobalMaxActive:  4,
		GlobalMaxQueued:  8,
		Gateway:          gw,
		GatewayClusterIP: "203.0.113.82",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.sandboxes = svcEnabled

	// Caller A sees exact 4 gateway fields (sorted models, 3 protocols, limits), no URL/token/IP, and zero gateway RPCs.
	recA := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandbox/capabilities", tokA, "", "")
	if recA.Code != http.StatusOK {
		t.Fatalf("caller-a capabilities: %d %s", recA.Code, recA.Body.String())
	}
	rawA := recA.Body.String()
	if strings.Contains(rawA, "203.0.113.82") || strings.Contains(rawA, "http://") || strings.Contains(rawA, "caller-b") || strings.Contains(rawA, tokA) {
		t.Fatalf("capabilities leaked sensitive or cross-caller data: %s", rawA)
	}
	var objA map[string]any
	if err := json.Unmarshal(recA.Body.Bytes(), &objA); err != nil {
		t.Fatal(err)
	}
	gwA, ok := objA["gateway"].(map[string]any)
	if !ok || len(gwA) != 4 {
		t.Fatalf("caller-a gateway must contain exactly 4 fields, got %#v", objA["gateway"])
	}
	var capsA sandbox.CapabilitiesView
	if err := json.Unmarshal(recA.Body.Bytes(), &capsA); err != nil {
		t.Fatal(err)
	}
	if !capsA.ModelCapabilityEnabled || capsA.Gateway == nil ||
		strings.Join(capsA.Gateway.Models, ",") != "claude-sonnet-4-5,gpt-5.4" ||
		strings.Join(capsA.Gateway.Protocols, ",") != "chat,messages,responses" ||
		capsA.Gateway.MaxRequests != 100 || capsA.Gateway.MaxConcurrent != 2 {
		t.Fatalf("unexpected caller-a gateway projection: %+v", capsA.Gateway)
	}
	if gw.calls != 0 {
		t.Fatalf("capabilities must not call gateway, got %d calls", gw.calls)
	}

	// Legacy client ignoring unknown gateway field still parses cleanly.
	var legacyClient struct {
		ContractVersion        string   `json:"contractVersion"`
		CallerID               string   `json:"callerId"`
		ModelCapabilityEnabled bool     `json:"modelCapabilityEnabled"`
		AllowedNetworks        []string `json:"allowedNetworks"`
	}
	if err := json.Unmarshal(recA.Body.Bytes(), &legacyClient); err != nil || legacyClient.CallerID != "caller-a" || !legacyClient.ModelCapabilityEnabled {
		t.Fatalf("legacy client decode failed: %+v err=%v", legacyClient, err)
	}

	// Caller B (no gateway policy) gets explicit gateway: null.
	recB := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandbox/capabilities", tokB, "", "")
	if recB.Code != http.StatusOK || !strings.Contains(recB.Body.String(), `"modelCapabilityEnabled":false`) || !strings.Contains(recB.Body.String(), `"gateway":null`) {
		t.Fatalf("caller-b without policy must get explicit gateway:null: %d %s", recB.Code, recB.Body.String())
	}

	// Online grant to Caller B is visible on the very next query, isolated from Caller A.
	if rec := doSandboxReq(t, srv.Handler(), http.MethodPatch, "/v1/admin/sandbox/callers/caller-b", srv.cfg.APIToken, "",
		`{"revision":1,"gateway":{"models":["o3-mini"],"maxRequests":25,"maxConcurrent":1}}`); rec.Code != http.StatusOK {
		t.Fatalf("grant caller-b gateway: %d %s", rec.Code, rec.Body.String())
	}
	recB2 := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandbox/capabilities", tokB, "", "")
	var capsB2 sandbox.CapabilitiesView
	if recB2.Code != http.StatusOK || json.Unmarshal(recB2.Body.Bytes(), &capsB2) != nil || !capsB2.ModelCapabilityEnabled || capsB2.Gateway == nil ||
		strings.Join(capsB2.Gateway.Models, ",") != "o3-mini" || capsB2.Gateway.MaxRequests != 25 || capsB2.Gateway.MaxConcurrent != 1 {
		t.Fatalf("caller-b updated capabilities: %d %s", recB2.Code, recB2.Body.String())
	}

	// Online revoke on Caller A returns explicit gateway: null immediately.
	if rec := doSandboxReq(t, srv.Handler(), http.MethodPatch, "/v1/admin/sandbox/callers/caller-a", srv.cfg.APIToken, "",
		`{"revision":1,"gateway":null}`); rec.Code != http.StatusOK {
		t.Fatalf("revoke caller-a gateway: %d %s", rec.Code, rec.Body.String())
	}
	recA2 := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandbox/capabilities", tokA, "", "")
	if recA2.Code != http.StatusOK || !strings.Contains(recA2.Body.String(), `"modelCapabilityEnabled":false`) || !strings.Contains(recA2.Body.String(), `"gateway":null`) {
		t.Fatalf("caller-a after revoke: %d %s", recA2.Code, recA2.Body.String())
	}

	// Platform gateway disabled while Caller B still has policy stored in SQLite -> explicit gateway: null!
	svcDisabled, err := sandbox.New(fixtureStore(srv), noopSandboxRuntime{}, sandbox.Options{
		GlobalMaxActive: 4,
		GlobalMaxQueued: 8,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.sandboxes = svcDisabled
	recBDisabled := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandbox/capabilities", tokB, "", "")
	if recBDisabled.Code != http.StatusOK || !strings.Contains(recBDisabled.Body.String(), `"modelCapabilityEnabled":false`) || !strings.Contains(recBDisabled.Body.String(), `"gateway":null`) {
		t.Fatalf("platform-disabled gateway must return explicit null even with stored policy: %d %s", recBDisabled.Code, recBDisabled.Body.String())
	}
}

func newTestServerWithStore(t *testing.T, token string, store *sqlite.Store, dbPath string) *Server {
	t.Helper()
	cfg := &config.Config{
		ListenAddr:    ":0",
		DBPath:        dbPath,
		LogLevel:      "error",
		APIToken:      token,
		MaxContainers: 10,
	}
	return newServer(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
}
