package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/config"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

type stubB1Gateway struct{}

func (stubB1Gateway) ExecutionInstance(context.Context) (string, error) { return "gw-http-1", nil }
func (stubB1Gateway) RegisterSandboxAuthorization(context.Context, string, sandbox.GatewayAuthorization) sandbox.GatewayRegisterOutcome {
	return sandbox.GatewayRegisterOutcome{Outcome: sandbox.OpSucceeded, InstanceID: "gw-http-1"}
}
func (stubB1Gateway) RevokeSandboxAuthorization(context.Context, string) sandbox.GatewayRevokeOutcome {
	return sandbox.GatewayRevokeOutcome{Outcome: sandbox.OpSucceeded, InstanceID: "gw-http-1"}
}

type stubB1Runtime struct {
	noopSandboxRuntime
	mu         sync.Mutex
	secrets    map[string]string
	secretUIDs map[string]string
	podUIDs    map[string]string
	creations  map[string]string
	lastCreds  *sandbox.GatewayExecCredentials
}

func newStubB1Runtime() *stubB1Runtime {
	return &stubB1Runtime{
		secrets:    make(map[string]string),
		secretUIDs: make(map[string]string),
		podUIDs:    make(map[string]string),
		creations:  make(map[string]string),
	}
}

func (r *stubB1Runtime) CreateSecret(_ context.Context, sandboxID, creationID string, _ time.Time, gatewayToken string) sandbox.CreateResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.secrets[sandboxID] = gatewayToken
	r.secretUIDs[sandboxID] = "sec-" + sandboxID[:8]
	r.creations[sandboxID] = creationID
	return sandbox.CreateResult{Name: "sbx-" + sandboxID + "-tls", UID: r.secretUIDs[sandboxID], Outcome: sandbox.OpSucceeded}
}
func (r *stubB1Runtime) ReadSecretGatewayToken(_ context.Context, sandboxID, expectedUID, expectedCreationID, expectedSHA string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.secretUIDs[sandboxID] != expectedUID || r.creations[sandboxID] != expectedCreationID {
		return "", sandbox.ErrRuntimeSecretInvalid
	}
	tok := r.secrets[sandboxID]
	sum := sha256.Sum256([]byte(tok))
	if hex.EncodeToString(sum[:]) != expectedSHA {
		return "", sandbox.ErrRuntimeSecretInvalid
	}
	return tok, nil
}
func (r *stubB1Runtime) CreatePod(_ context.Context, spec sandbox.PodSpec) sandbox.CreateResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.podUIDs[spec.SandboxID] = "pod-" + spec.SandboxID[:8]
	return sandbox.CreateResult{Name: "sbx-" + spec.SandboxID, UID: r.podUIDs[spec.SandboxID], Outcome: sandbox.OpSucceeded}
}
func (r *stubB1Runtime) GetPod(_ context.Context, sandboxID string) (sandbox.ObservedPod, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return sandbox.ObservedPod{Exists: true, Name: "sbx-" + sandboxID, UID: r.podUIDs[sandboxID], IP: "127.0.0.1", Phase: sandbox.PodPhaseRunning, Owned: true, CreationID: r.creations[sandboxID]}, nil
}
func (r *stubB1Runtime) GetPodForCleanup(ctx context.Context, sandboxID string) (sandbox.ObservedPod, error) {
	return r.GetPod(ctx, sandboxID)
}
func (r *stubB1Runtime) VerifyReady(_ context.Context, exp sandbox.ReadyExpectation) (daemonv1.ReadyResponse, error) {
	now := daemonv1.FormatTimestamp(time.Now().UTC())
	return daemonv1.ReadyResponse{
		ProtocolVersion: daemonv1.ProtocolVersion, SandboxID: exp.SandboxID, PodUID: exp.PodUID,
		DaemonVersion: "0.2.0", Lifecycle: daemonv1.LifecycleRunning,
		DeadlineAt: daemonv1.FormatTimestamp(exp.DeadlineAt), IdleTimeoutSeconds: exp.IdleTimeoutSeconds,
		IdleSince: now, ServerTime: now, WorkRoot: daemonv1.MountWorkRoot,
		Network: exp.Network, GatewayInjectionSupported: exp.Network == sandbox.NetworkGatewayOnly,
	}, nil
}
func (r *stubB1Runtime) SubmitExec(_ context.Context, _, _ string, req daemonv1.ExecRequest, gwCreds *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error) {
	r.mu.Lock()
	r.lastCreds = gwCreds
	r.mu.Unlock()
	now := daemonv1.FormatTimestamp(time.Now().UTC())
	return daemonv1.ExecState{
		ExecID: req.ExecID, OpKey: req.OpKey, RequestFingerprint: req.RequestFingerprint,
		Status: daemonv1.ExecStatusRunning, Source: daemonv1.SourceSandbox, StartedAt: &now,
	}, http.StatusAccepted, nil
}

func TestSandboxB1HTTPPermissionsAndExecInjectionContract(t *testing.T) {
	srv := newTestServer(t, genTestBearer(t))
	tokGW := genTestBearer(t)
	tokOff := genTestBearer(t)
	srv.cfg.SandboxEnabled = true
	srv.cfg.SandboxGlobalMaxActive = 4
	srv.cfg.SandboxGlobalMaxQueued = 8
	srv.cfg.SandboxGatewayClusterIP = "10.96.0.82"
	srv.cfg.SandboxCallers = []config.SandboxCaller{
		{
			CallerPolicy: sandbox.CallerPolicy{
				CallerID: "caller-gw", MaxActive: 2, MaxQueued: 4,
				Gateway: &sandbox.CallerGatewayPolicy{Models: []string{"gpt-5.4"}, MaxRequests: 50, MaxConcurrent: 2},
			},
			Tokens: []string{tokGW},
		},
		{
			CallerPolicy: sandbox.CallerPolicy{CallerID: "caller-off", MaxActive: 2, MaxQueued: 4},
			Tokens:       []string{tokOff},
		},
	}
	tmpls := []sandbox.TemplateSpec{
		{
			Name: "codex-sandbox", Platform: sandbox.PlatformLinuxAMD64,
			ImageDigest:       "registry.example.internal/sandbox/codex@sha256:1111111111111111111111111111111111111111111111111111111111111111",
			DaemonImageDigest: "registry.example.internal/ap/ap-sandbox-daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222",
			UID:               1000, GID: 1000, DefaultWorkdir: "/work/workspace",
			DefaultNetwork: sandbox.NetworkGatewayOnly, ResourceProfile: sandbox.ResourceProfileStandard,
		},
	}
	rt := newStubB1Runtime()
	svc, err := sandbox.New(fixtureStore(srv), rt, sandbox.Options{
		GlobalMaxActive:  4,
		GlobalMaxQueued:  8,
		Callers:          []sandbox.CallerPolicy{srv.cfg.SandboxCallers[0].CallerPolicy, srv.cfg.SandboxCallers[1].CallerPolicy},
		Templates:        tmpls,
		Gateway:          stubB1Gateway{},
		GatewayClusterIP: "10.96.0.82",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.sandboxes = svc

	do := func(token, method, path, idempKey, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		if idempKey != "" {
			req.Header.Set("Idempotency-Key", idempKey)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// Capabilities differ per caller.
	recGW := do(tokGW, http.MethodGet, "/v1/sandbox/capabilities", "", "")
	if recGW.Code != http.StatusOK || !strings.Contains(recGW.Body.String(), `"modelCapabilityEnabled":true`) || !strings.Contains(recGW.Body.String(), `"gateway-only"`) {
		t.Fatalf("caller-gw capabilities = %d %s", recGW.Code, recGW.Body.String())
	}
	recOff := do(tokOff, http.MethodGet, "/v1/sandbox/capabilities", "", "")
	if recOff.Code != http.StatusOK || !strings.Contains(recOff.Body.String(), `"modelCapabilityEnabled":false`) || strings.Contains(recOff.Body.String(), `"gateway-only"`) {
		t.Fatalf("caller-off capabilities = %d %s", recOff.Code, recOff.Body.String())
	}

	// Unauthorized caller gets 403 SANDBOX_CAPABILITY_FORBIDDEN on gateway-only create.
	recForbid := do(tokOff, http.MethodPost, "/v1/sandboxes", "k-off-forbid", `{"template":"codex-sandbox"}`)
	if recForbid.Code != http.StatusForbidden || !strings.Contains(recForbid.Body.String(), "SANDBOX_CAPABILITY_FORBIDDEN") {
		t.Fatalf("unauthorized caller create = %d %s", recForbid.Code, recForbid.Body.String())
	}

	// Authorized caller creates gateway-only sandbox and drives it to Ready.
	recCreate := do(tokGW, http.MethodPost, "/v1/sandboxes", "k-gw-http-1", `{"template":"codex-sandbox"}`)
	if recCreate.Code != http.StatusAccepted {
		t.Fatalf("authorized create = %d %s", recCreate.Code, recCreate.Body.String())
	}
	var sb sandbox.SandboxView
	if err := json.Unmarshal(recCreate.Body.Bytes(), &sb); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		svc.Step(context.Background())
		svc.WaitIdle()
	}

	// POST /execs with injectGateway=true -> 202 + injectGateway:true + verified mTLS creds.
	recExec := do(tokGW, http.MethodPost, "/v1/sandboxes/"+sb.ID+"/execs", "op-codex-1",
		`{"argv":["codex","exec","--json","--skip-git-repo-check","-"],"injectGateway":true}`)
	if recExec.Code != http.StatusAccepted || !strings.Contains(recExec.Body.String(), `"injectGateway":true`) {
		t.Fatalf("injected POST /execs = %d %s", recExec.Code, recExec.Body.String())
	}
	if rt.lastCreds == nil || rt.lastCreds.URL != daemonv1.GatewayExecURL || rt.lastCreds.Token == "" {
		t.Fatal("incorrect mTLS gateway credentials")
	}

	// Same opKey with injectGateway toggled to false -> 409 SANDBOX_IDEMPOTENCY_CONFLICT.
	recConflict := do(tokGW, http.MethodPost, "/v1/sandboxes/"+sb.ID+"/execs", "op-codex-1",
		`{"argv":["codex","exec","--json","--skip-git-repo-check","-"],"injectGateway":false}`)
	if recConflict.Code != http.StatusConflict || !strings.Contains(recConflict.Body.String(), "SANDBOX_IDEMPOTENCY_CONFLICT") {
		t.Fatalf("toggling injectGateway must return 409 conflict, got %d %s", recConflict.Code, recConflict.Body.String())
	}

	// Cross-caller access -> 404 SANDBOX_NOT_FOUND.
	recCross := do(tokOff, http.MethodPost, "/v1/sandboxes/"+sb.ID+"/execs", "op-cross", `{"argv":["true"]}`)
	if recCross.Code != http.StatusNotFound || !strings.Contains(recCross.Body.String(), "SANDBOX_NOT_FOUND") {
		t.Fatalf("cross-caller POST /execs = %d %s", recCross.Code, recCross.Body.String())
	}
}
