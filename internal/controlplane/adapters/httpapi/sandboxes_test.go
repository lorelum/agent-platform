package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"

	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

func genTestBearer(t *testing.T) string {
	t.Helper()
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return "sbx_" + hex.EncodeToString(b[:])
}

type noopSandboxRuntime struct{}

func (noopSandboxRuntime) CreateSecret(context.Context, string, string, time.Time, string) sandbox.CreateResult {
	return sandbox.CreateResult{Outcome: sandbox.OpNeverStarted}
}
func (noopSandboxRuntime) ReadSecretGatewayToken(context.Context, string, string, string, string) (string, error) {
	return "", sandbox.ErrRuntimeSecretInvalid
}
func (noopSandboxRuntime) CreatePod(context.Context, sandbox.PodSpec) sandbox.CreateResult {
	return sandbox.CreateResult{Outcome: sandbox.OpNeverStarted}
}
func (noopSandboxRuntime) GetSecret(context.Context, string) (sandbox.ObservedSecret, error) {
	return sandbox.ObservedSecret{}, nil
}
func (noopSandboxRuntime) GetSecretForCleanup(context.Context, string) (sandbox.ObservedSecret, error) {
	return sandbox.ObservedSecret{}, nil
}
func (noopSandboxRuntime) GetPod(context.Context, string) (sandbox.ObservedPod, error) {
	return sandbox.ObservedPod{}, nil
}
func (noopSandboxRuntime) GetPodForCleanup(context.Context, string) (sandbox.ObservedPod, error) {
	return sandbox.ObservedPod{}, nil
}
func (noopSandboxRuntime) DeletePod(context.Context, string, string) sandbox.DeleteResult {
	return sandbox.DeleteResult{Outcome: sandbox.OpSucceeded, Gone: true}
}
func (noopSandboxRuntime) DeleteSecret(context.Context, string, string) sandbox.DeleteResult {
	return sandbox.DeleteResult{Outcome: sandbox.OpSucceeded, Gone: true}
}
func (noopSandboxRuntime) VerifyReady(context.Context, sandbox.ReadyExpectation) (daemonv1.ReadyResponse, error) {
	return daemonv1.ReadyResponse{}, sandbox.ErrRuntimeDaemonUnreachable
}
func (noopSandboxRuntime) GetDaemonStatus(context.Context, string, string) (daemonv1.StatusResponse, error) {
	return daemonv1.StatusResponse{}, sandbox.ErrRuntimeDaemonUnreachable
}
func (noopSandboxRuntime) IdleFence(context.Context, string, string) (daemonv1.IdleFenceResponse, error) {
	return daemonv1.IdleFenceResponse{}, sandbox.ErrRuntimeDaemonUnreachable
}
func (noopSandboxRuntime) StopDaemon(context.Context, string, string, daemonv1.StopRequest) (daemonv1.StopResponse, error) {
	return daemonv1.StopResponse{}, sandbox.ErrRuntimeDaemonUnreachable
}
func (noopSandboxRuntime) StreamUpload(context.Context, sandbox.UploadStreamRequest) (daemonv1.UploadState, int, error) {
	return daemonv1.UploadState{}, 0, sandbox.ErrRuntimeDaemonUnreachable
}
func (noopSandboxRuntime) GetUpload(context.Context, string, string, string, bool) (daemonv1.UploadState, error) {
	return daemonv1.UploadState{}, sandbox.ErrRuntimeDaemonUnreachable
}
func (noopSandboxRuntime) FenceUploadAbsent(context.Context, string, string, string, bool) (daemonv1.UploadFenceAbsentResponse, error) {
	return daemonv1.UploadFenceAbsentResponse{}, sandbox.ErrRuntimeDaemonUnreachable
}
func (noopSandboxRuntime) StreamFile(context.Context, string, string, string, time.Duration, time.Duration) (*sandbox.FileStream, error) {
	return nil, sandbox.ErrRuntimeDaemonUnreachable
}
func (noopSandboxRuntime) StreamExport(context.Context, string, string, []byte, time.Duration, time.Duration) (*sandbox.ExportStream, error) {
	return nil, sandbox.ErrRuntimeDaemonUnreachable
}
func (noopSandboxRuntime) SubmitExec(context.Context, string, string, daemonv1.ExecRequest, *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error) {
	return daemonv1.ExecState{}, 0, sandbox.ErrRuntimeDaemonUnreachable
}
func (noopSandboxRuntime) ListExecs(context.Context, string, string, bool) ([]daemonv1.ExecState, error) {
	return nil, sandbox.ErrRuntimeDaemonUnreachable
}
func (noopSandboxRuntime) GetExec(context.Context, string, string, string, int, bool) (daemonv1.ExecState, error) {
	return daemonv1.ExecState{}, sandbox.ErrRuntimeDaemonUnreachable
}
func (noopSandboxRuntime) FenceExecAbsent(context.Context, string, string, string, bool) (daemonv1.ExecFenceAbsentResponse, error) {
	return daemonv1.ExecFenceAbsentResponse{}, sandbox.ErrRuntimeDaemonUnreachable
}
func (noopSandboxRuntime) KillExec(context.Context, string, string, string, int) (daemonv1.ExecState, int, error) {
	return daemonv1.ExecState{}, 0, sandbox.ErrRuntimeDaemonUnreachable
}
func (noopSandboxRuntime) ReadExecLogs(context.Context, string, string, string, string, int64, int64) (sandbox.ExecLogSlice, error) {
	return sandbox.ExecLogSlice{}, sandbox.ErrRuntimeDaemonUnreachable
}

func seedHTTPCallers(t *testing.T, srv *Server, seeds []sandbox.CallerSeed) {
	t.Helper()
	if err := fixtureStore(srv).BootstrapSandboxCallers(t.Context(), func() ([]sandbox.CallerSeed, error) { return seeds, nil }); err != nil {
		t.Fatal(err)
	}
}

func seedHTTPAssets(t *testing.T, srv *Server, templates []sandbox.TemplateSpec) {
	t.Helper()
	store := fixtureStore(srv)
	ctx := t.Context()
	if len(templates) == 0 {
		return
	}
	if d, err := store.GetSandboxDaemon(ctx); err != nil {
		t.Fatal(err)
	} else if d.ImageDigest == nil || *d.ImageDigest != templates[0].DaemonImageDigest {
		if _, err := store.PutSandboxDaemon(ctx, templates[0].DaemonImageDigest, d.Revision); err != nil {
			t.Fatal(err)
		}
	}
	for _, tmpl := range templates {
		managed := sandbox.ManagedTemplate{
			Name:            tmpl.Name,
			Platform:        tmpl.Platform,
			ImageDigest:     tmpl.ImageDigest,
			UID:             tmpl.UID,
			GID:             tmpl.GID,
			DefaultWorkdir:  tmpl.DefaultWorkdir,
			DefaultNetwork:  tmpl.DefaultNetwork,
			ResourceProfile: tmpl.ResourceProfile,
			DefaultEnv:      tmpl.DefaultEnv,
			Enabled:         true,
		}
		if existing, err := store.GetManagedSandboxTemplate(ctx, tmpl.Name); err == nil {
			env := managed.DefaultEnv
			if env == nil {
				env = map[string]string{}
			}
			if _, err := store.UpdateSandboxTemplate(ctx, tmpl.Name, sandbox.TemplatePatch{
				Revision:        existing.Revision,
				Platform:        &managed.Platform,
				ImageDigest:     &managed.ImageDigest,
				UID:             &managed.UID,
				GID:             &managed.GID,
				DefaultWorkdir:  &managed.DefaultWorkdir,
				DefaultNetwork:  &managed.DefaultNetwork,
				ResourceProfile: &managed.ResourceProfile,
				DefaultEnv:      &env,
				Enabled:         &managed.Enabled,
			}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if _, err := store.CreateSandboxTemplate(ctx, managed); err != nil {
			t.Fatal(err)
		}
	}
}

func newSandboxHTTPServer(t *testing.T) (srv *Server, tokenA, tokenB, tokenZero string) {
	t.Helper()
	srv = newTestServer(t, genTestBearer(t))
	tokenA = genTestBearer(t)
	tokenB = genTestBearer(t)
	tokenZero = genTestBearer(t)
	srv.cfg.SandboxEnabled = true
	srv.cfg.SandboxGlobalMaxActive = 4
	srv.cfg.SandboxGlobalMaxQueued = 4
	seedHTTPCallers(t, srv, []sandbox.CallerSeed{
		{CallerPolicy: sandbox.CallerPolicy{CallerID: "caller-a", MaxActive: 2, MaxQueued: 2}, Digests: [][32]byte{sha256.Sum256([]byte(tokenA))}},
		{CallerPolicy: sandbox.CallerPolicy{CallerID: "caller-b", MaxActive: 2, MaxQueued: 2}, Digests: [][32]byte{sha256.Sum256([]byte(tokenB))}},
		{CallerPolicy: sandbox.CallerPolicy{CallerID: "caller-zero", MaxActive: 0, MaxQueued: 2}, Digests: [][32]byte{sha256.Sum256([]byte(tokenZero))}},
	})
	tmpl := sandbox.TemplateSpec{
		Name:              "ubuntu-node-offline",
		Platform:          sandbox.PlatformLinuxAMD64,
		ImageDigest:       "registry.example.internal/sandbox/ubuntu-node@sha256:1111111111111111111111111111111111111111111111111111111111111111",
		DaemonImageDigest: "registry.example.internal/ap/ap-sandbox-daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222",
		UID:               1000,
		GID:               1000,
		DefaultWorkdir:    "/work/workspace",
		DefaultNetwork:    sandbox.NetworkNone,
		ResourceProfile:   sandbox.ResourceProfileStandard,
		DefaultEnv:        map[string]string{"LANG": "C.UTF-8"},
	}
	seedHTTPAssets(t, srv, []sandbox.TemplateSpec{tmpl})
	svc, err := sandbox.New(fixtureStore(srv), noopSandboxRuntime{}, sandbox.Options{
		GlobalMaxActive: 4,
		GlobalMaxQueued: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.sandboxes = svc
	return srv, tokenA, tokenB, tokenZero
}

func doSandboxReq(t *testing.T, h http.Handler, method, path, token, idemKey, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestSandboxDisabledReturnsUniform503(t *testing.T) {
	srv := newTestServer(t, genTestBearer(t))
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/sandbox/capabilities"},
		{http.MethodGet, "/v1/sandbox/templates"},
		{http.MethodGet, "/v1/sandbox/templates/ubuntu-node-offline"},
		{http.MethodGet, "/v1/sandbox/create-keys/k1"},
		{http.MethodPost, "/v1/sandboxes"},
		{http.MethodGet, "/v1/sandboxes"},
		{http.MethodGet, "/v1/sandboxes/11111111-1111-4111-8111-111111111111"},
		{http.MethodDelete, "/v1/sandboxes/11111111-1111-4111-8111-111111111111"},
	} {
		rec := doSandboxReq(t, srv.Handler(), tc.method, tc.path, "", "", "")
		body := decodeError(t, rec)
		if rec.Code != http.StatusServiceUnavailable || body.Error.Code != "SANDBOX_UNAVAILABLE" {
			t.Fatalf("%s %s disabled: got %d %+v", tc.method, tc.path, rec.Code, body.Error)
		}
	}
}

func TestSandboxAuthIsolationDuplicateHeadersAndRotation(t *testing.T) {
	srv, tokenA, tokenB, _ := newSandboxHTTPServer(t)

	// Management token, cookie, missing token, and duplicate Authorization headers must all fail with 401.
	for name, tok := range map[string]string{
		"none":       "",
		"management": srv.cfg.APIToken,
		"wrong":      genTestBearer(t),
	} {
		rec := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandbox/capabilities", tok, "", "")
		body := decodeError(t, rec)
		if rec.Code != http.StatusUnauthorized || body.Error.Code != "UNAUTHORIZED" {
			t.Fatalf("auth %s: got %d %+v", name, rec.Code, body.Error)
		}
	}

	// Cookie alone must not authenticate sandbox routes.
	reqCookie := httptest.NewRequest(http.MethodGet, "/v1/sandbox/capabilities", nil)
	reqCookie.AddCookie(&http.Cookie{Name: "ap_console_session", Value: "fake-session"})
	recCookie := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recCookie, reqCookie)
	if recCookie.Code != http.StatusUnauthorized {
		t.Fatalf("cookie auth got %d, want 401", recCookie.Code)
	}

	// Duplicate Authorization headers must fail 401 even if one is valid.
	reqDupAuth := httptest.NewRequest(http.MethodGet, "/v1/sandbox/capabilities", nil)
	reqDupAuth.Header.Add("Authorization", "Bearer "+tokenA)
	reqDupAuth.Header.Add("Authorization", "Bearer "+tokenB)
	recDupAuth := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recDupAuth, reqDupAuth)
	if recDupAuth.Code != http.StatusUnauthorized {
		t.Fatalf("duplicate Authorization got %d, want 401", recDupAuth.Code)
	}

	// Duplicate Idempotency-Key headers must fail 400.
	reqDupKey := httptest.NewRequest(http.MethodPost, "/v1/sandboxes", strings.NewReader(`{"template":"ubuntu-node-offline"}`))
	reqDupKey.Header.Set("Authorization", "Bearer "+tokenA)
	reqDupKey.Header.Add("Idempotency-Key", "k1")
	reqDupKey.Header.Add("Idempotency-Key", "k2")
	recDupKey := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recDupKey, reqDupKey)
	if recDupKey.Code != http.StatusBadRequest || decodeError(t, recDupKey).Error.Code != "INVALID_ARGUMENT" {
		t.Fatalf("duplicate Idempotency-Key got %d %s", recDupKey.Code, recDupKey.Body.String())
	}

	// Sandbox bearer must not access management routes.
	for _, path := range []string{"/v1/containers", "/v1/gateway/config"} {
		rec := doSandboxReq(t, srv.Handler(), http.MethodGet, path, tokenA, "", "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("sandbox bearer on %s got %d, want 401", path, rec.Code)
		}
	}

	// Create as caller-a, then rotate caller-a's token (same callerId) -> still owns sandbox & createKey!
	createRec := doSandboxReq(t, srv.Handler(), http.MethodPost, "/v1/sandboxes", tokenA, "rot-key-1", `{"template":"ubuntu-node-offline"}`)
	if createRec.Code != http.StatusAccepted {
		t.Fatalf("create: %d %s", createRec.Code, createRec.Body.String())
	}
	var created sandbox.SandboxView
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	const adminPath = "/v1/admin/sandbox/callers/caller-a/tokens"
	rotation := doSandboxReq(t, srv.Handler(), "POST", adminPath, srv.cfg.APIToken, "", `{"revision":1}`)
	var issued sandbox.IssuedKey
	if rotation.Code != 201 || json.Unmarshal(rotation.Body.Bytes(), &issued) != nil || len(issued.Caller.KeyIDs) != 2 || rotation.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("issue status %d", rotation.Code)
	}
	rotatedTokenA := issued.Token
	if rec := doSandboxReq(t, srv.Handler(), "GET", "/v1/sandboxes/"+created.ID, tokenA, "", ""); rec.Code != 200 {
		t.Fatal("old key stopped during overlap")
	}
	if rec := doSandboxReq(t, srv.Handler(), "DELETE", adminPath+"/"+issued.Caller.KeyIDs[0]+"?revision=2", srv.cfg.APIToken, "", ""); rec.Code != 200 {
		t.Fatalf("revoke status %d", rec.Code)
	}
	// Old token rejected:
	if rec := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandboxes/"+created.ID, tokenA, "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old token after rotation got %d, want 401", rec.Code)
	}
	// New token reads same sandbox & createKey:
	if rec := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandboxes/"+created.ID, rotatedTokenA, "", ""); rec.Code != http.StatusOK {
		t.Fatalf("rotated token GET id got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandbox/create-keys/rot-key-1", rotatedTokenA, "", ""); rec.Code != http.StatusOK {
		t.Fatalf("rotated token GET create-key got %d %s", rec.Code, rec.Body.String())
	}
}

func TestSandboxOwnershipHidingContractsAndErrors(t *testing.T) {
	srv, tokenA, tokenB, tokenZero := newSandboxHTTPServer(t)

	// Capabilities & Templates
	capRec := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandbox/capabilities", tokenA, "", "")
	if capRec.Code != http.StatusOK || !strings.Contains(capRec.Body.String(), `"callerId":"caller-a"`) || !strings.Contains(capRec.Body.String(), `"modelCapabilityEnabled":false`) {
		t.Fatalf("capabilities: %d %s", capRec.Code, capRec.Body.String())
	}
	tmplListRec := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandbox/templates", tokenA, "", "")
	if tmplListRec.Code != http.StatusOK || !strings.Contains(tmplListRec.Body.String(), `"ubuntu-node-offline"`) {
		t.Fatalf("templates list: %d %s", tmplListRec.Code, tmplListRec.Body.String())
	}
	tmplMissingRec := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandbox/templates/nope", tokenA, "", "")
	if got := decodeError(t, tmplMissingRec); tmplMissingRec.Code != http.StatusNotFound || got.Error.Code != "SANDBOX_NOT_FOUND" {
		t.Fatalf("missing template: %d %+v", tmplMissingRec.Code, got.Error)
	}

	// Create 202 + Location, replay 200, conflict 409
	c1 := doSandboxReq(t, srv.Handler(), http.MethodPost, "/v1/sandboxes", tokenA, "run-01:case-a", `{"template":"ubuntu-node-offline","network":"none"}`)
	if c1.Code != http.StatusAccepted {
		t.Fatalf("first POST: %d %s", c1.Code, c1.Body.String())
	}
	var s1 sandbox.SandboxView
	if err := json.Unmarshal(c1.Body.Bytes(), &s1); err != nil {
		t.Fatal(err)
	}
	if c1.Header().Get("Location") != "/v1/sandboxes/"+s1.ID {
		t.Fatalf("Location=%q", c1.Header().Get("Location"))
	}

	replay := doSandboxReq(t, srv.Handler(), http.MethodPost, "/v1/sandboxes", tokenA, "run-01:case-a", `{"template":"ubuntu-node-offline"}`)
	if replay.Code != http.StatusOK {
		t.Fatalf("replay POST: %d %s", replay.Code, replay.Body.String())
	}
	conflict := doSandboxReq(t, srv.Handler(), http.MethodPost, "/v1/sandboxes", tokenA, "run-01:case-a", `{"template":"ubuntu-node-offline","ttlSeconds":3600}`)
	if got := decodeError(t, conflict); conflict.Code != http.StatusConflict || got.Error.Code != "SANDBOX_IDEMPOTENCY_CONFLICT" {
		t.Fatalf("conflict POST: %d %+v", conflict.Code, got.Error)
	}

	// Read-only createKey lookup matches example 1A-1 digest!
	lookup := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandbox/create-keys/run-01:case-a", tokenA, "", "")
	if lookup.Code != http.StatusOK {
		t.Fatalf("create-key lookup: %d %s", lookup.Code, lookup.Body.String())
	}
	var lk sandbox.CreateKeyView
	if err := json.Unmarshal(lookup.Body.Bytes(), &lk); err != nil {
		t.Fatal(err)
	}
	if lk.Sandbox.ID != s1.ID || lk.RequestFingerprint != "sha256:2e6035c7277bfbaa17f2fdf6fd6e3b44ce1d149f31d63f71c935dc5cc8f44048" {
		t.Fatalf("unexpected lookup: %+v", lk)
	}

	// Ownership hiding BEFORE parameter validation:
	// Caller B passing ?waitMs=5000 on Caller A's sandboxId or createKey MUST get identical 404 SANDBOX_NOT_FOUND!
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/sandboxes/" + s1.ID},
		{http.MethodGet, "/v1/sandboxes/" + s1.ID + "?waitMs=5000"},
		{http.MethodDelete, "/v1/sandboxes/" + s1.ID},
		{http.MethodGet, "/v1/sandbox/create-keys/run-01:case-a"},
		{http.MethodGet, "/v1/sandbox/create-keys/run-01:case-a?waitMs=5000"},
		{http.MethodGet, "/v1/sandboxes/does-not-exist"},
	} {
		rec := doSandboxReq(t, srv.Handler(), tc.method, tc.path, tokenB, "", "")
		body := decodeError(t, rec)
		if rec.Code != http.StatusNotFound || body.Error.Code != "SANDBOX_NOT_FOUND" || body.Error.Message != "sandbox not found" {
			t.Fatalf("cross-caller/missing %s %s: got %d %+v", tc.method, tc.path, rec.Code, body.Error)
		}
	}

	// Own caller passing ?waitMs=1000 MUST be rejected with 400 INVALID_ARGUMENT!
	for _, path := range []string{"/v1/sandboxes/" + s1.ID + "?waitMs=1000", "/v1/sandbox/create-keys/run-01:case-a?waitMs=1000"} {
		rec := doSandboxReq(t, srv.Handler(), http.MethodGet, path, tokenA, "", "")
		body := decodeError(t, rec)
		if rec.Code != http.StatusBadRequest || body.Error.Code != "INVALID_ARGUMENT" {
			t.Fatalf("waitMs on %s: got %d %+v", path, rec.Code, body.Error)
		}
	}

	// Validation & policy errors (all verified against OpenAPI Error.code via decodeError -> assertAPIErrorContract)
	errCases := []struct {
		name   string
		token  string
		key    string
		body   string
		status int
		code   string
	}{
		{"model disabled", tokenA, "k-gw", `{"template":"ubuntu-node-offline","network":"gateway-only"}`, 422, "SANDBOX_MODEL_CAPABILITY_DISABLED"},
		{"quota exceeded", tokenZero, "k-zero", `{"template":"ubuntu-node-offline"}`, 422, "SANDBOX_QUOTA_EXCEEDED"},
		{"profile forbidden", tokenA, "k-prof", `{"template":"ubuntu-node-offline","resourceProfile":"gpu-large"}`, 403, "SANDBOX_CAPABILITY_FORBIDDEN"},
		{"unknown field", tokenA, "k-unk", `{"template":"ubuntu-node-offline","extra":1}`, 400, "INVALID_ARGUMENT"},
		{"dotdot key", tokenA, "..", `{"template":"ubuntu-node-offline"}`, 400, "INVALID_ARGUMENT"},
		{"dot key", tokenA, ".", `{"template":"ubuntu-node-offline"}`, 400, "INVALID_ARGUMENT"},
		{"label value > 64B", tokenA, "k-lbl", `{"template":"ubuntu-node-offline","labels":{"k":"` + strings.Repeat("a", 65) + `"}}`, 400, "INVALID_ARGUMENT"},
		{"null body", tokenA, "k-null", `null`, 400, "INVALID_ARGUMENT"},
		{"null ttlSeconds rejected", tokenA, "k-null-ttl", `{"template":"ubuntu-node-offline","ttlSeconds":null}`, 400, "INVALID_ARGUMENT"},
		{"null network rejected", tokenA, "k-null-net", `{"template":"ubuntu-node-offline","network":null}`, 400, "INVALID_ARGUMENT"},
		{"null labels rejected", tokenA, "k-null-lbls", `{"template":"ubuntu-node-offline","labels":null}`, 400, "INVALID_ARGUMENT"},
		{"null label value rejected", tokenA, "k-null-lblv", `{"template":"ubuntu-node-offline","labels":{"env":null}}`, 400, "INVALID_ARGUMENT"},
		{"wrong case Template rejected", tokenA, "k-case-1", `{"Template":"ubuntu-node-offline"}`, 400, "INVALID_ARGUMENT"},
		{"wrong case TtlSeconds rejected", tokenA, "k-case-2", `{"template":"ubuntu-node-offline","TtlSeconds":300}`, 400, "INVALID_ARGUMENT"},
		{"duplicate JSON key rejected", tokenA, "k-dup-json", `{"template":"ubuntu-node-offline","template":"ubuntu-node-offline"}`, 400, "INVALID_ARGUMENT"},
		{"float timeout rejected", tokenA, "k-float", `{"template":"ubuntu-node-offline","ttlSeconds":120.5}`, 400, "INVALID_ARGUMENT"},
		{"invalid UTF-8 bytes in body rejected", tokenA, "k-bad-utf8", "{\"template\":\"ubuntu-node-offline\",\"labels\":{\"k\":\"bad\xffbyte\"}}", 400, "INVALID_ARGUMENT"},
		{"invalid UTF-8 bytes in key rejected", tokenA, "bad\xffkey", `{"template":"ubuntu-node-offline"}`, 400, "INVALID_ARGUMENT"},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doSandboxReq(t, srv.Handler(), http.MethodPost, "/v1/sandboxes", tc.token, tc.key, tc.body)
			got := decodeError(t, rec)
			if rec.Code != tc.status || got.Error.Code != tc.code {
				t.Fatalf("got %d %+v, want %d %s", rec.Code, got.Error, tc.status, tc.code)
			}
		})
	}

	// Fill caller-a's queue (maxQueued=2; 1 already queued), 3rd returns 429 SANDBOX_QUEUE_FULL with Retry-After!
	c2 := doSandboxReq(t, srv.Handler(), http.MethodPost, "/v1/sandboxes", tokenA, "run-01:case-b", `{"template":"ubuntu-node-offline"}`)
	if c2.Code != http.StatusAccepted {
		t.Fatalf("second POST: %d %s", c2.Code, c2.Body.String())
	}
	qFull := doSandboxReq(t, srv.Handler(), http.MethodPost, "/v1/sandboxes", tokenA, "run-01:case-c", `{"template":"ubuntu-node-offline"}`)
	if got := decodeError(t, qFull); qFull.Code != http.StatusTooManyRequests || got.Error.Code != "SANDBOX_QUEUE_FULL" || qFull.Header().Get("Retry-After") == "" {
		t.Fatalf("queue full: %d Retry-After=%q %+v", qFull.Code, qFull.Header().Get("Retry-After"), got.Error)
	}

	// List pagination: caller-a sees 2 queued items paginated 1-by-1; caller-b sees 0!
	page1Rec := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandboxes?state=queued&limit=1", tokenA, "", "")
	if page1Rec.Code != http.StatusOK {
		t.Fatalf("list page 1: %d %s", page1Rec.Code, page1Rec.Body.String())
	}
	var p1 sandbox.SandboxPage
	if err := json.Unmarshal(page1Rec.Body.Bytes(), &p1); err != nil || len(p1.Items) != 1 || p1.NextCursor == nil {
		t.Fatalf("unexpected page 1: %+v err=%v", p1, err)
	}
	page2Rec := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandboxes?state=queued&limit=1&cursor="+*p1.NextCursor, tokenA, "", "")
	var p2 sandbox.SandboxPage
	if err := json.Unmarshal(page2Rec.Body.Bytes(), &p2); err != nil || len(p2.Items) != 1 || p2.NextCursor != nil || p2.Items[0].ID == p1.Items[0].ID {
		t.Fatalf("unexpected page 2: %+v err=%v", p2, err)
	}
	otherListRec := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandboxes", tokenB, "", "")
	var pb sandbox.SandboxPage
	if err := json.Unmarshal(otherListRec.Body.Bytes(), &pb); err != nil || len(pb.Items) != 0 || pb.NextCursor != nil {
		t.Fatalf("caller-b must see empty list: %+v err=%v", pb, err)
	}
}
