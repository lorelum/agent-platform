package sandbox_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite/sqlitetest"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

type fakeGateway struct {
	mu           sync.Mutex
	instanceID   string
	instanceErr  error
	registerHook func(ctx context.Context, authID string, auth sandbox.GatewayAuthorization) (sandbox.GatewayRegisterOutcome, bool)
	revokeHook   func(ctx context.Context, authID string) (sandbox.GatewayRevokeOutcome, bool)

	registered    map[string]sandbox.GatewayAuthorization
	revoked       map[string]bool
	registerCalls int
	revokeCalls   int
}

func newFakeGateway(instanceID string) *fakeGateway {
	return &fakeGateway{
		instanceID: instanceID,
		registered: make(map[string]sandbox.GatewayAuthorization),
		revoked:    make(map[string]bool),
	}
}

func (g *fakeGateway) ExecutionInstance(_ context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.instanceErr != nil {
		return "", g.instanceErr
	}
	return g.instanceID, nil
}

func (g *fakeGateway) RegisterSandboxAuthorization(ctx context.Context, authID string, auth sandbox.GatewayAuthorization) sandbox.GatewayRegisterOutcome {
	g.mu.Lock()
	g.registerCalls++
	hook := g.registerHook
	inst := g.instanceID
	g.mu.Unlock()
	if hook != nil {
		if res, handled := hook(ctx, authID, auth); handled {
			return res
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.registered[authID] = auth
	return sandbox.GatewayRegisterOutcome{Outcome: sandbox.OpSucceeded, InstanceID: inst}
}

func (g *fakeGateway) RevokeSandboxAuthorization(ctx context.Context, authID string) sandbox.GatewayRevokeOutcome {
	g.mu.Lock()
	g.revokeCalls++
	hook := g.revokeHook
	g.mu.Unlock()
	if hook != nil {
		if res, handled := hook(ctx, authID); handled {
			return res
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.revoked[authID] = true
	return sandbox.GatewayRevokeOutcome{Outcome: sandbox.OpSucceeded}
}

func gatewayCodexTemplate() sandbox.TemplateSpec {
	return sandbox.TemplateSpec{
		Name:              "codex-sandbox",
		Platform:          sandbox.PlatformLinuxAMD64,
		ImageDigest:       testTemplateImage,
		DaemonImageDigest: testDaemonImage,
		UID:               1000,
		GID:               1000,
		DefaultWorkdir:    "/work/workspace",
		DefaultNetwork:    sandbox.NetworkGatewayOnly,
		ResourceProfile:   sandbox.ResourceProfileStandard,
		DefaultEnv:        map[string]string{"LANG": "C.UTF-8"},
	}
}

func newB1Service(t *testing.T, store sandbox.Store, rt *fakeRuntime, gw sandbox.GatewayAuthorizer, gwIP string, clock *fakeClock, callers []sandbox.CallerPolicy) *sandbox.Service {
	t.Helper()
	if callers == nil {
		callers = []sandbox.CallerPolicy{
			{
				CallerID:  "caller-gw",
				MaxActive: 2,
				MaxQueued: 4,
				Gateway: &sandbox.CallerGatewayPolicy{
					Models:        []string{"gpt-5.4"},
					MaxRequests:   100,
					MaxConcurrent: 2,
				},
			},
			{
				CallerID:  "caller-offline",
				MaxActive: 2,
				MaxQueued: 4,
			},
		}
	}
	setCallers(t, store, callers)
	setAssets(t, store, []sandbox.TemplateSpec{defaultTemplate(), gatewayCodexTemplate()})
	svc, err := sandbox.New(store, rt, sandbox.Options{
		GlobalMaxActive:        4,
		GlobalMaxQueued:        8,
		Gateway:                gw,
		GatewayClusterIP:       gwIP,
		PollInterval:           10 * time.Millisecond,
		UnresolvedPollInterval: time.Second,
		UnresolvedWindow:       30 * time.Second,
		Now:                    clock.Now,
	})
	if err != nil {
		t.Fatalf("sandbox.New: %v", err)
	}
	return svc
}

func TestSandboxB1PolicyBindingAcrossQueueProvisioningAndReady(t *testing.T) {
	ctx := context.Background()
	clock := newFakeClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
	store, _ := sqlitetest.New(t)
	rt := newFakeRuntime(clock)
	gw := newFakeGateway("gw-inst-1")

	// Canonical fingerprint is order-independent and excludes credentials.
	fpA := sandbox.ComputeGatewayPolicyFingerprint(&sandbox.CallerGatewayPolicy{Models: []string{"m-b", "m-a"}, MaxRequests: 100, MaxConcurrent: 2})
	fpB := sandbox.ComputeGatewayPolicyFingerprint(&sandbox.CallerGatewayPolicy{Models: []string{"m-a", "m-b"}, MaxRequests: 100, MaxConcurrent: 2})
	if fpA == "" || fpA != fpB {
		t.Fatalf("canonical policy fingerprint must be order-independent: %q vs %q", fpA, fpB)
	}

	legacy := sha256.Sum256([]byte(`{"maxConcurrent":2,"maxRequests":100,"models":["m-a","m-b"],"protocols":["responses"]}`))
	if fpA == "sha256:"+hex.EncodeToString(legacy[:]) {
		t.Fatal("a responses-only sandbox must not match the expanded policy")
	}

	origCallers := []sandbox.CallerPolicy{{
		CallerID: "caller-gw", MaxActive: 2, MaxQueued: 8,
		Gateway: &sandbox.CallerGatewayPolicy{Models: []string{"gpt-5.4"}, MaxRequests: 100, MaxConcurrent: 2},
	}}
	svc1 := newB1Service(t, store, rt, gw, "10.96.0.82", clock, origCallers)

	// Bring one gateway-only sandbox to Ready and execute one injected Exec + enable export.
	var lastCreds *sandbox.GatewayExecCredentials
	rt.onSubmitExec = func(_ context.Context, _, _ string, req daemonv1.ExecRequest, creds *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error, bool) {
		lastCreds = creds
		nowStr := daemonv1.FormatTimestamp(clock.Now())
		clean := true
		zero := 0
		return daemonv1.ExecState{
			ExecID: req.ExecID, OpKey: req.OpKey, RequestFingerprint: req.RequestFingerprint,
			Status: daemonv1.ExecStatusSucceeded, Source: daemonv1.SourceSandbox,
			ExitCode: &zero, ReapClean: &clean, StartedAt: &nowStr, FinishedAt: &nowStr,
		}, http.StatusAccepted, nil, true
	}
	rt.onStreamExport = func(_ context.Context, _, _ string, _ []byte, _, _ time.Duration) (*sandbox.ExportStream, error, bool) {
		return &sandbox.ExportStream{
			ContentType: "multipart/mixed; boundary=b1", ExportFormat: daemonv1.ExportHeaderFormatV1,
			Source: daemonv1.SourceSandbox, Body: io.NopCloser(strings.NewReader("ok")),
		}, nil, true
	}

	readySB, _, err := svc1.Create(ctx, "caller-gw", "k-ready", sandbox.CreateRequest{Template: "codex-sandbox"})
	if err != nil {
		t.Fatal(err)
	}
	stepAndWait(ctx, svc1, 4)
	injExec, created, err := svc1.SubmitExec(ctx, "caller-gw", readySB.ID, "op-inj-1", sandbox.ExecRequest{
		Argv: []string{"codex", "exec"}, InjectGateway: boolPtr(true),
	})
	if err != nil || !created || lastCreds == nil {
		t.Fatalf("initial injected exec failed: %+v err=%v", injExec, err)
	}

	// Queue two more gateway-only sandboxes: one stays queued; one is dequeued into provisioning (before PUT).
	queuedSB, _, err := svc1.Create(ctx, "caller-gw", "k-queued", sandbox.CreateRequest{Template: "codex-sandbox"})
	if err != nil {
		t.Fatal(err)
	}
	provSB, _, err := svc1.Create(ctx, "caller-gw", "k-prov", sandbox.CreateRequest{Template: "codex-sandbox"})
	if err != nil {
		t.Fatal(err)
	}
	// Claim provSB into provisioning manually (simulating crash right after dequeue, before PUT).
	if _, err := store.ClaimNextQueuedSandbox(ctx, clock.Now(), 10, func(sandbox.CallerPolicy, string) sandbox.DequeueDecision {
		return sandbox.DequeueDecision{
			Authorized:               true,
			MaxActive:                10,
			GatewayPolicyFingerprint: sandbox.ComputeGatewayPolicyFingerprint(origCallers[0].Gateway),
		}
	}); err != nil {
		t.Fatal(err)
	}
	// Note: FIFO claimed queuedSB into provisioning and left provSB queued; identify both cleanly.
	qRec, _ := store.GetSandboxInternal(ctx, queuedSB.ID)
	pRec, _ := store.GetSandboxInternal(ctx, provSB.ID)
	inProvID, stillQueuedID := queuedSB.ID, provSB.ID
	if qRec.State == sandbox.StateQueued && pRec.State == sandbox.StateProvisioning {
		inProvID, stillQueuedID = provSB.ID, queuedSB.ID
	}

	// Restart CP with same caller's policy CHANGED (expanded models AND changed maxRequests/maxConcurrent):
	// both expansion and narrowing must mismatch the bound policy fingerprint.
	for _, tc := range []struct {
		name   string
		policy *sandbox.CallerGatewayPolicy
	}{
		{"expanded-models", &sandbox.CallerGatewayPolicy{Models: []string{"gpt-5.4", "gpt-5.4-pro"}, MaxRequests: 100, MaxConcurrent: 2}},
		{"narrowed-quota", &sandbox.CallerGatewayPolicy{Models: []string{"gpt-5.4"}, MaxRequests: 20, MaxConcurrent: 1}},
	} {
		svcChanged := newB1Service(t, store, rt, gw, "10.96.0.82", clock, []sandbox.CallerPolicy{{
			CallerID: "caller-gw", MaxActive: 4, MaxQueued: 8, Gateway: tc.policy,
		}})

		// 1. Ready sandbox MUST block NEW injectGateway=true with 403 ErrCapabilityForbidden (no token delivered!).
		lastCreds = nil
		if _, _, err := svcChanged.SubmitExec(ctx, "caller-gw", readySB.ID, "op-new-"+tc.name, sandbox.ExecRequest{
			Argv: []string{"codex"}, InjectGateway: boolPtr(true),
		}); !errors.Is(err, sandbox.ErrCapabilityForbidden) || lastCreds != nil {
			t.Fatalf("%s: new injectGateway must fail 403 without token, err=%v creds=%+v", tc.name, err, lastCreds)
		}
		// 2. Existing opKey replay, ordinary injectGateway=false exec, Get, GetByCreateKey, Export MUST still work!
		if rep, c, err := svcChanged.SubmitExec(ctx, "caller-gw", readySB.ID, "op-inj-1", sandbox.ExecRequest{
			Argv: []string{"codex", "exec"}, InjectGateway: boolPtr(true),
		}); err != nil || c || rep.ExecID != injExec.ExecID {
			t.Fatalf("%s: same-key replay broken: %+v c=%v err=%v", tc.name, rep, c, err)
		}
		if _, c, err := svcChanged.SubmitExec(ctx, "caller-gw", readySB.ID, "op-plain-"+tc.name, sandbox.ExecRequest{
			Argv: []string{"env"},
		}); err != nil || !c || lastCreds != nil {
			t.Fatalf("%s: ordinary exec broken: c=%v creds=%+v err=%v", tc.name, c, lastCreds, err)
		}
		if _, err := svcChanged.GetByCreateKey(ctx, "caller-gw", "k-ready"); err != nil {
			t.Fatalf("%s: GetByCreateKey broken: %v", tc.name, err)
		}
		expRes, err := svcChanged.Export(ctx, sandbox.ExportParams{
			CallerID: "caller-gw", SandboxID: readySB.ID,
			Request: []byte(`{"paths":["workspace"]}`),
		})
		if err != nil {
			t.Fatalf("%s: Export broken: %v", tc.name, err)
		}
		_ = expRes.Stream.Body.Close()

		// 3. Queued sandbox bound to old policy MUST NOT dequeue; provisioning sandbox fails without registering PUT!
		regBefore := gw.registerCalls
		stepAndWait(ctx, svcChanged, 4)
		if gw.registerCalls != regBefore {
			t.Fatalf("%s: mismatched provisioning/queued sandbox must NEVER register with gateway", tc.name)
		}
		qView, _ := svcChanged.Get(ctx, "caller-gw", stillQueuedID)
		if qView.State != sandbox.StateQueued {
			t.Fatalf("%s: queued sandbox with old policy must not dequeue, got %q", tc.name, qView.State)
		}
		pView, _ := svcChanged.Get(ctx, "caller-gw", inProvID)
		if pView.State != sandbox.StateTerminated || pView.TerminationReason == nil || *pView.TerminationReason != sandbox.ReasonProvisioningFailed {
			t.Fatalf("%s: provisioning sandbox with old policy must fail provisioning_failed, got %+v", tc.name, pView)
		}
	}

	// New sandbox created under the updated policy CAN dequeue and reach Ready, and old Ready sandbox can be deleted!
	svcNew := newB1Service(t, store, rt, gw, "10.96.0.82", clock, []sandbox.CallerPolicy{{
		CallerID: "caller-gw", MaxActive: 4, MaxQueued: 8,
		Gateway: &sandbox.CallerGatewayPolicy{Models: []string{"gpt-5.4", "gpt-5.4-pro"}, MaxRequests: 200, MaxConcurrent: 4},
	}})
	newSB, _, err := svcNew.Create(ctx, "caller-gw", "k-new-policy", sandbox.CreateRequest{Template: "codex-sandbox"})
	if err != nil {
		t.Fatal(err)
	}
	stepAndWait(ctx, svcNew, 4)
	if v, _ := svcNew.Get(ctx, "caller-gw", newSB.ID); v.State != sandbox.StateReady {
		t.Fatalf("new sandbox under updated policy must reach Ready, got %+v", v)
	}
	if _, status, err := svcNew.Delete(ctx, "caller-gw", readySB.ID); err != nil || status != http.StatusAccepted {
		t.Fatalf("Delete old Ready sandbox after policy change: status=%d err=%v", status, err)
	}
	stepAndWait(ctx, svcNew, 4)
	if v, _ := svcNew.Get(ctx, "caller-gw", readySB.ID); v.State != sandbox.StateTerminated {
		t.Fatalf("old Ready sandbox must terminate cleanly: %+v", v)
	}
}

func TestSandboxB1PermissionsExecInjectionAndDisabledCleanup(t *testing.T) {
	ctx := context.Background()
	clock := newFakeClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
	store, _ := sqlitetest.New(t)
	rt := newFakeRuntime(clock)
	gw := newFakeGateway("gw-inst-1")
	svc := newB1Service(t, store, rt, gw, "10.96.0.82", clock, nil)

	// Per-caller capabilities & template defaultNetwork override.
	capGW, _ := svc.Capabilities(ctx, "caller-gw")
	capOff, _ := svc.Capabilities(ctx, "caller-offline")
	if !capGW.ModelCapabilityEnabled || len(capGW.AllowedNetworks) != 2 || capOff.ModelCapabilityEnabled || len(capOff.AllowedNetworks) != 1 {
		t.Fatalf("capabilities mismatch: gw=%+v off=%+v", capGW, capOff)
	}
	if _, _, err := svc.Create(ctx, "caller-offline", "k-forbid", sandbox.CreateRequest{Template: "codex-sandbox"}); !errors.Is(err, sandbox.ErrCapabilityForbidden) {
		t.Fatalf("offline caller on gateway-only template err=%v, want ErrCapabilityForbidden", err)
	}
	if off, c, err := svc.Create(ctx, "caller-offline", "k-none-override", sandbox.CreateRequest{Template: "codex-sandbox", Network: strPtr(sandbox.NetworkNone)}); err != nil || !c || off.Network != sandbox.NetworkNone {
		t.Fatalf("override to none failed: %+v c=%v err=%v", off, c, err)
	}

	var podSpecsMu sync.Mutex
	podSpecs := make(map[string]sandbox.PodSpec)
	rt.onCreatePod = func(_ context.Context, spec sandbox.PodSpec) (sandbox.CreateResult, bool) {
		podSpecsMu.Lock()
		podSpecs[spec.SandboxID] = spec
		podSpecsMu.Unlock()
		return sandbox.CreateResult{}, false
	}
	gwSB, _, err := svc.Create(ctx, "caller-gw", "k-gw-1", sandbox.CreateRequest{Template: "codex-sandbox"})
	if err != nil || gwSB.Network != sandbox.NetworkGatewayOnly {
		t.Fatalf("gateway-only Create = %+v err=%v", gwSB, err)
	}
	stepAndWait(ctx, svc, 4)

	podSpecsMu.Lock()
	gotSpec := podSpecs[gwSB.ID]
	podSpecsMu.Unlock()
	if gotSpec.Network != sandbox.NetworkGatewayOnly || gotSpec.GatewayClusterIP != "10.96.0.82" {
		t.Fatalf("CreatePod spec mismatch: %+v", gotSpec)
	}

	// Ordinary vs injected Exec, toggle conflict, cross-caller 404, opKey recovery.
	var gotPlainCreds, gotInjCreds *sandbox.GatewayExecCredentials
	rt.onSubmitExec = func(_ context.Context, _, _ string, req daemonv1.ExecRequest, creds *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error, bool) {
		if req.InjectGateway {
			gotInjCreds = creds
		} else {
			gotPlainCreds = creds
		}
		nowStr := daemonv1.FormatTimestamp(clock.Now())
		clean := true
		zero := 0
		return daemonv1.ExecState{
			ExecID: req.ExecID, OpKey: req.OpKey, RequestFingerprint: req.RequestFingerprint,
			Status: daemonv1.ExecStatusSucceeded, Source: daemonv1.SourceSandbox,
			ExitCode: &zero, ReapClean: &clean, StartedAt: &nowStr, FinishedAt: &nowStr,
		}, http.StatusAccepted, nil, true
	}
	if _, _, err := svc.SubmitExec(ctx, "caller-gw", gwSB.ID, "op-plain", sandbox.ExecRequest{Argv: []string{"env"}}); err != nil || gotPlainCreds != nil {
		t.Fatalf("ordinary exec must not inject creds: creds=%+v err=%v", gotPlainCreds, err)
	}
	injExec, _, err := svc.SubmitExec(ctx, "caller-gw", gwSB.ID, "op-codex", sandbox.ExecRequest{Argv: []string{"codex"}, InjectGateway: boolPtr(true)})
	if err != nil || gotInjCreds == nil || gotInjCreds.URL != daemonv1.GatewayExecURL {
		t.Fatalf("injected exec failed: creds=%+v err=%v", gotInjCreds, err)
	}
	sum := sha256.Sum256([]byte(gotInjCreds.Token))
	auth := gw.registered["sbx-"+gwSB.ID]
	if !slices.Equal(auth.Protocols, []string{"chat", "messages", "responses"}) {
		t.Fatalf("sandbox registered protocols %v", auth.Protocols)
	}
	if hex.EncodeToString(sum[:]) != auth.TokenSHA256 {
		t.Fatal("injected token digest mismatch against gateway registration")
	}
	if _, _, err := svc.SubmitExec(ctx, "caller-gw", gwSB.ID, "op-codex", sandbox.ExecRequest{Argv: []string{"codex"}, InjectGateway: boolPtr(false)}); !errors.Is(err, sandbox.ErrIdempotencyConflict) {
		t.Fatalf("toggle injectGateway err=%v, want ErrIdempotencyConflict", err)
	}
	if _, _, err := svc.SubmitExec(ctx, "caller-offline", gwSB.ID, "op-x", sandbox.ExecRequest{Argv: []string{"true"}}); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("cross-caller err=%v, want ErrNotFound", err)
	}
	if rec, err := svc.GetExecByKey(ctx, "caller-gw", gwSB.ID, "op-codex"); err != nil || rec.ExecID != injExec.ExecID {
		t.Fatalf("GetExecByKey = %+v err=%v", rec, err)
	}

	// Disabling deployment model capability blocks new creates/injections while still cleaning up existing gateway-only sandboxes.
	svcDisabled := newB1Service(t, store, rt, gw, "", clock, nil)
	if _, _, err := svcDisabled.Create(ctx, "caller-gw", "k-disabled", sandbox.CreateRequest{Template: "codex-sandbox"}); !errors.Is(err, sandbox.ErrModelCapabilityDisabled) {
		t.Fatalf("create while disabled err=%v, want ErrModelCapabilityDisabled", err)
	}
	if _, _, err := svcDisabled.SubmitExec(ctx, "caller-gw", gwSB.ID, "op-disabled-inj", sandbox.ExecRequest{Argv: []string{"codex"}, InjectGateway: boolPtr(true)}); !errors.Is(err, sandbox.ErrModelCapabilityDisabled) {
		t.Fatalf("new injectGateway while disabled err=%v, want ErrModelCapabilityDisabled", err)
	}
	if _, status, err := svcDisabled.Delete(ctx, "caller-gw", gwSB.ID); err != nil || status != http.StatusAccepted {
		t.Fatalf("Delete while disabled = %d err=%v", status, err)
	}
	stepAndWait(ctx, svcDisabled, 4)
	if v, _ := svcDisabled.Get(ctx, "caller-gw", gwSB.ID); v.State != sandbox.StateTerminated || !gw.revoked["sbx-"+gwSB.ID] {
		t.Fatalf("existing sandbox must clean up & revoke while disabled: %+v revoked=%v", v, gw.revoked["sbx-"+gwSB.ID])
	}
}

func TestSandboxB1RecoveryAndUnifiedCleanupBoundaries(t *testing.T) {
	ctx := context.Background()

	for _, reason := range []string{sandbox.ReasonGatewayCapacityExhausted, sandbox.ReasonGatewayUnavailable} {
		t.Run(reason, func(t *testing.T) {
			clock := newFakeClock(time.Now().UTC().Truncate(time.Second))
			store, _ := sqlitetest.New(t)
			rt := newFakeRuntime(clock)
			gw := newFakeGateway("gw-inst-1")
			if reason == sandbox.ReasonGatewayUnavailable {
				gw.instanceErr = errors.New("offline")
			} else {
				gw.registerHook = func(context.Context, string, sandbox.GatewayAuthorization) (sandbox.GatewayRegisterOutcome, bool) {
					return sandbox.GatewayRegisterOutcome{Outcome: sandbox.OpRejected, CapacityExhausted: true}, true
				}
			}
			svc := newB1Service(t, store, rt, gw, "10.96.0.82", clock, nil)
			sb, created, err := svc.Create(ctx, "caller-gw", "k-register", sandbox.CreateRequest{Template: "codex-sandbox"})
			if err != nil || !created || sb.State != sandbox.StateQueued {
				t.Fatalf("accept: %+v %v", sb, err)
			}
			stepAndWait(ctx, svc, 3)
			view, err := svc.Get(ctx, "caller-gw", sb.ID)
			if err != nil || view.State != sandbox.StateTerminated || view.TerminationReason == nil || *view.TerminationReason != reason || rt.secretCreates != 0 || rt.podCreates != 0 {
				t.Fatalf("gateway failure: %+v %v", view, err)
			}
		})
	}
	t.Run("crash after gateway PUT before Secret never re-signs and revokes auth", func(t *testing.T) {
		clock := newFakeClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
		store, _ := sqlitetest.New(t)
		rt := newFakeRuntime(clock)
		gw := newFakeGateway("gw-inst-1")
		svc1 := newB1Service(t, store, rt, gw, "10.96.0.82", clock, nil)

		sb, _, err := svc1.Create(ctx, "caller-gw", "k-crash-secret", sandbox.CreateRequest{Template: "codex-sandbox"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.ClaimNextQueuedSandbox(ctx, clock.Now(), 4, func(sandbox.CallerPolicy, string) sandbox.DequeueDecision {
			return sandbox.DequeueDecision{
				Authorized: true, MaxActive: 2,
				GatewayPolicyFingerprint: sandbox.ComputeGatewayPolicyFingerprint(&sandbox.CallerGatewayPolicy{Models: []string{"gpt-5.4"}, MaxRequests: 100, MaxConcurrent: 2}),
			}
		}); err != nil {
			t.Fatal(err)
		}
		if ok, err := store.BeginGatewayAuthRegister(ctx, sb.ID, "gw-inst-1", strings.Repeat("f", 64), clock.Now()); err != nil || !ok {
			t.Fatalf("BeginGatewayAuthRegister: %v %v", ok, err)
		}
		if err := store.ConfirmGatewayAuthRegister(ctx, sb.ID, "gw-inst-1", clock.Now()); err != nil {
			t.Fatal(err)
		}

		svc2 := newB1Service(t, store, rt, gw, "10.96.0.82", clock, nil)
		stepAndWait(ctx, svc2, 5)
		got, _ := svc2.Get(ctx, "caller-gw", sb.ID)
		if got.State != sandbox.StateTerminated || got.TerminationReason == nil || *got.TerminationReason != sandbox.ReasonProvisioningFailed ||
			gw.registerCalls != 0 || rt.secretCreates != 0 || !gw.revoked["sbx-"+sb.ID] {
			t.Fatalf("unexpected crash-before-secret recovery: view=%+v reg=%d sec=%d revoked=%v", got, gw.registerCalls, rt.secretCreates, gw.revoked["sbx-"+sb.ID])
		}
	})

	t.Run("late in-flight PUT racing with DELETE is retained and revoked", func(t *testing.T) {
		clock := newFakeClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
		store, _ := sqlitetest.New(t)
		rt := newFakeRuntime(clock)
		gw := newFakeGateway("gw-inst-1")

		putStarted, releasePut := make(chan struct{}), make(chan struct{})
		gw.registerHook = func(_ context.Context, authID string, auth sandbox.GatewayAuthorization) (sandbox.GatewayRegisterOutcome, bool) {
			close(putStarted)
			<-releasePut
			gw.mu.Lock()
			gw.registered[authID] = auth
			gw.mu.Unlock()
			return sandbox.GatewayRegisterOutcome{Outcome: sandbox.OpSucceeded, InstanceID: "gw-inst-1"}, true
		}

		svc := newB1Service(t, store, rt, gw, "10.96.0.82", clock, nil)
		sb, _, _ := svc.Create(ctx, "caller-gw", "k-late-put", sandbox.CreateRequest{Template: "codex-sandbox"})
		svc.Step(ctx)
		<-putStarted

		if _, status, err := svc.Delete(ctx, "caller-gw", sb.ID); err != nil || status != http.StatusAccepted {
			t.Fatalf("DELETE during PUT = %d err=%v", status, err)
		}
		close(releasePut)
		svc.WaitIdle()

		rec, _ := store.GetSandboxInternal(ctx, sb.ID)
		if rec.GatewayAuthOp != sandbox.OpSucceeded || rt.secretCreates != 0 || rt.podCreates != 0 {
			t.Fatalf("late PUT lost or created resources: op=%q sec=%d pod=%d", rec.GatewayAuthOp, rt.secretCreates, rt.podCreates)
		}
		stepAndWait(ctx, svc, 4)
		if got, _ := svc.Get(ctx, "caller-gw", sb.ID); got.State != sandbox.StateTerminated || !gw.revoked["sbx-"+sb.ID] {
			t.Fatalf("expected terminated + revoked: %+v revoked=%v", got, gw.revoked["sbx-"+sb.ID])
		}
	})

	t.Run("unknown PUT is not cleared by DELETE 200 OK, preserves unresolved_since, and skips remote call once expired", func(t *testing.T) {
		clock := newFakeClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
		store, _ := sqlitetest.New(t)
		rt := newFakeRuntime(clock)
		gw := newFakeGateway("gw-inst-1")
		gw.registerHook = func(_ context.Context, _ string, _ sandbox.GatewayAuthorization) (sandbox.GatewayRegisterOutcome, bool) {
			return sandbox.GatewayRegisterOutcome{Outcome: sandbox.OpUnknown, Err: errors.New("timeout")}, true
		}

		svc := newB1Service(t, store, rt, gw, "10.96.0.82", clock, nil)
		ttl := 120
		sb, _, _ := svc.Create(ctx, "caller-gw", "k-unknown-put", sandbox.CreateRequest{Template: "codex-sandbox", TTLSeconds: &ttl})
		stepAndWait(ctx, svc, 4)

		rec, _ := store.GetSandboxInternal(ctx, sb.ID)
		if rec.State != sandbox.StateTerminating || rec.TerminationReason != sandbox.ReasonGatewayRegistrationUnknown || rec.GatewayAuthCleaned || !rec.PodCleaned || !rec.SecretCleaned || gw.registerCalls != 1 {
			t.Fatalf("unknown PUT must stay terminating with physical cleaned and 1 PUT: %+v puts=%d", rec, gw.registerCalls)
		}

		if gw.revokeCalls != 1 {
			t.Fatalf("expected one prompt revoke without repeated DELETEs on nudges, got %d", gw.revokeCalls)
		}
		clock.Advance(35 * time.Second)
		stepAndWait(ctx, svc, 2)
		rec1, _ := store.GetSandboxInternal(ctx, sb.ID)
		if rec1.UnresolvedSince == "" {
			t.Fatalf("expected unresolved_since set: %+v", rec1)
		}
		clock.Advance(35 * time.Second)
		stepAndWait(ctx, svc, 2)
		rec2, _ := store.GetSandboxInternal(ctx, sb.ID)
		if rec2.UnresolvedSince != rec1.UnresolvedSince || rec2.State != sandbox.StateTerminating {
			t.Fatalf("unresolved_since reset across ticks: %q -> %q", rec1.UnresolvedSince, rec2.UnresolvedSince)
		}

		// Past deadlineAt: expiry checked FIRST -> converges WITHOUT calling remote Revoke!
		gw.mu.Lock()
		revokesBeforeExpiry := gw.revokeCalls
		gw.mu.Unlock()
		clock.Advance(55 * time.Second)
		stepAndWait(ctx, svc, 3)
		rec3, _ := store.GetSandboxInternal(ctx, sb.ID)
		gw.mu.Lock()
		revokesAfterExpiry := gw.revokeCalls
		gw.mu.Unlock()
		if rec3.State != sandbox.StateTerminated || !rec3.GatewayAuthCleaned || revokesAfterExpiry != revokesBeforeExpiry {
			t.Fatalf("expired unknown auth must finalize without remote revoke: state=%q cleaned=%v revokes=%d->%d",
				rec3.State, rec3.GatewayAuthCleaned, revokesBeforeExpiry, revokesAfterExpiry)
		}
	})

	t.Run("blocked revocation during Pod outage releases the physical cleanup slot", func(t *testing.T) {
		clock := newFakeClock(time.Now().UTC().Truncate(time.Second))
		store, _ := sqlitetest.New(t)
		rt, gw := newFakeRuntime(clock), newFakeGateway("gw-inst-1")
		svc := newTestService(t, store, rt, clock, func(o *testOptions) {
			o.CleanupConcurrency = 1
			o.Gateway, o.GatewayClusterIP = gw, "192.0.2.10"
			o.Callers[0].Gateway = &sandbox.CallerGatewayPolicy{Models: []string{"gpt-5.4"}, MaxRequests: 10, MaxConcurrent: 1}
		})
		create := func(network string) string {
			sb, _, err := svc.Create(ctx, "caller-a", network, sandbox.CreateRequest{Template: defaultTemplate().Name, Network: &network})
			if err != nil {
				t.Fatal(err)
			}
			return sb.ID
		}
		model, offline := create(sandbox.NetworkGatewayOnly), create(sandbox.NetworkNone)
		stepAndWait(ctx, svc, 4)
		rt.onGetPod = func(_ context.Context, id string, cleanup bool) (sandbox.ObservedPod, error, bool) {
			if cleanup && id == model {
				return sandbox.ObservedPod{}, errors.New("Pod observation unavailable"), true
			}
			return sandbox.ObservedPod{}, nil, false
		}
		started, release := make(chan struct{}), make(chan struct{})
		gw.revokeHook = func(ctx context.Context, _ string) (sandbox.GatewayRevokeOutcome, bool) {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return sandbox.GatewayRevokeOutcome{Outcome: sandbox.OpUnknown}, true
		}
		_, _, _ = svc.Delete(ctx, "caller-a", model)
		svc.Step(ctx)
		select {
		case <-started:
		case <-time.After(time.Second):
			close(release)
			svc.WaitIdle()
			t.Fatal("no revocation while Pod cleanup stalled")
		}
		_, _, err := svc.Delete(ctx, "caller-a", offline)
		svc.Step(ctx)
		close(release)
		svc.WaitIdle()
		row, readErr := store.GetSandboxInternal(ctx, offline)
		if err != nil || readErr != nil || !row.PodCleaned || !row.SecretCleaned {
			t.Fatalf("offline cleanup blocked: %+v %v %v", row, err, readErr)
		}
	})

	t.Run("physical early pause still revokes gateway auth; unreachable Revoke does not block physical cleanup", func(t *testing.T) {
		clock := newFakeClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
		store, _ := sqlitetest.New(t)
		rt := newFakeRuntime(clock)
		gw := newFakeGateway("gw-inst-1")
		svc := newB1Service(t, store, rt, gw, "10.96.0.82", clock, nil)

		// Case A: Pod attribution/GetPod fails transiently during terminating -> gateway auth STILL revoked in same pass!
		sbA, _, _ := svc.Create(ctx, "caller-gw", "k-phys-pause", sandbox.CreateRequest{Template: "codex-sandbox"})
		stepAndWait(ctx, svc, 4)
		rt.onGetPod = func(_ context.Context, id string, forCleanup bool) (sandbox.ObservedPod, error, bool) {
			if id == sbA.ID && forCleanup {
				return sandbox.ObservedPod{}, errors.New("k8s api blip"), true
			}
			return sandbox.ObservedPod{}, nil, false
		}
		_, _, _ = svc.Delete(ctx, "caller-gw", sbA.ID)
		stepAndWait(ctx, svc, 2)
		recA, _ := store.GetSandboxInternal(ctx, sbA.ID)
		if recA.PodCleaned || !recA.GatewayAuthCleaned || !gw.revoked["sbx-"+sbA.ID] {
			t.Fatalf("physical early pause must still revoke gateway auth: podCleaned=%v gwCleaned=%v revoked=%v",
				recA.PodCleaned, recA.GatewayAuthCleaned, gw.revoked["sbx-"+sbA.ID])
		}
		rt.onGetPod = nil
		stepAndWait(ctx, svc, 4)

		// Case B: Gateway unreachable -> physical Pod & Secret STILL deleted; converges when gateway recovers.
		sbB, _, _ := svc.Create(ctx, "caller-gw", "k-gw-down", sandbox.CreateRequest{Template: "codex-sandbox"})
		stepAndWait(ctx, svc, 4)
		gw.mu.Lock()
		gw.revokeHook = func(_ context.Context, _ string) (sandbox.GatewayRevokeOutcome, bool) {
			return sandbox.GatewayRevokeOutcome{Outcome: sandbox.OpUnknown, Err: errors.New("down")}, true
		}
		gw.mu.Unlock()
		rt.onGetSecret = func(context.Context, string, bool) (sandbox.ObservedSecret, error, bool) {
			return sandbox.ObservedSecret{}, errors.New("secret unavailable"), true
		}
		_, _, _ = svc.Delete(ctx, "caller-gw", sbB.ID)
		stepAndWait(ctx, svc, 1)
		clock.Advance(35 * time.Second)
		stepAndWait(ctx, svc, 1)
		if row, err := store.GetSandboxInternal(ctx, sbB.ID); err != nil || row.UnresolvedSince == "" || row.SecretCleaned {
			t.Fatalf("missing unresolved Secret: %+v %v", row, err)
		}
		rt.onGetSecret = nil
		clock.Advance(2 * time.Second)
		stepAndWait(ctx, svc, 1)
		recB, _ := store.GetSandboxInternal(ctx, sbB.ID)
		if recB.UnresolvedSince != "" || recB.UnresolvedDetail != "" {
			t.Fatalf("stale Secret warning after handoff: %s", recB.UnresolvedDetail)
		}
		before := gw.revokeCalls
		stepAndWait(ctx, svc, 1)
		if gw.revokeCalls == before {
			t.Fatal("resolved Secret throttled first revocation")
		}
		if recB.State != sandbox.StateTerminating || !recB.PodCleaned || !recB.SecretCleaned || recB.GatewayAuthCleaned {
			t.Fatalf("unreachable gateway must not block physical cleanup: %+v", recB)
		}
		// Restart with both budgets set to one. The obligation remains, but no
		// original resources remain to charge against the next offline sandbox.
		setCallers(t, store, []sandbox.CallerPolicy{{CallerID: "caller-gw", MaxActive: 1, MaxQueued: 1}})
		setAssets(t, store, []sandbox.TemplateSpec{gatewayCodexTemplate()})
		svc, err := sandbox.New(store, rt, sandbox.Options{
			GlobalMaxActive: 1, GlobalMaxQueued: 1, CleanupConcurrency: 1,
			Gateway: gw, Now: clock.Now,
		})
		if err != nil {
			t.Fatal(err)
		}
		offline, _, err := svc.Create(ctx, "caller-gw", "k-offline", sandbox.CreateRequest{Template: "codex-sandbox", Network: strPtr(sandbox.NetworkNone)})
		if err != nil {
			t.Fatal(err)
		}
		stepAndWait(ctx, svc, 3)
		if view, err := svc.Get(ctx, "caller-gw", offline.ID); err != nil || view.State != sandbox.StateReady {
			t.Fatalf("single-slot none blocked: %+v %v", view, err)
		}
		if row, err := store.GetSandboxInternal(ctx, sbB.ID); err != nil || row.State != sandbox.StateTerminating || row.GatewayAuthCleaned || row.RetentionExpiresAt != "" {
			t.Fatalf("lost revocation: %+v %v", row, err)
		}
		// Hold one revocation across a whole scheduling pass. With a shared
		// single cleanup slot the offline Pod would never be dispatched.
		release := make(chan struct{})
		gw.revokeHook = func(ctx context.Context, _ string) (sandbox.GatewayRevokeOutcome, bool) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return sandbox.GatewayRevokeOutcome{Outcome: sandbox.OpUnknown}, true
		}
		svc.Step(ctx)
		_, _, deleteErr := svc.Delete(ctx, "caller-gw", offline.ID)
		svc.Step(ctx)
		close(release)
		svc.WaitIdle()
		if row, err := store.GetSandboxInternal(ctx, offline.ID); deleteErr != nil || err != nil || !row.PodCleaned || !row.SecretCleaned {
			t.Fatalf("revocation blocked physical cleanup: %+v %v %v", row, deleteErr, err)
		}
		gw.revokeHook = nil
		clock.Advance(2 * time.Second)
		stepAndWait(ctx, svc, 4)
		if gotB, _ := svc.Get(ctx, "caller-gw", sbB.ID); gotB.State != sandbox.StateTerminated {
			t.Fatalf("expected convergence after gateway recovery: %+v", gotB)
		}
	})

	t.Run("provisioning drift and old daemon fail startup; post-Ready gateway restart preserves live sandbox", func(t *testing.T) {
		clock := newFakeClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
		store, _ := sqlitetest.New(t)
		rt := newFakeRuntime(clock)
		gw := newFakeGateway("gw-inst-1")
		svc := newB1Service(t, store, rt, gw, "10.96.0.82", clock, nil)

		// Old daemon rejected at VerifyReady -> provisioning_failed + revoke.
		rt.onVerifyReady = func(_ context.Context, exp sandbox.ReadyExpectation) (daemonv1.ReadyResponse, error, bool) {
			return daemonv1.ReadyResponse{}, sandbox.ErrRuntimeIdentityInvalid, true
		}
		sbOld, _, _ := svc.Create(ctx, "caller-gw", "k-old-daemon", sandbox.CreateRequest{Template: "codex-sandbox"})
		stepAndWait(ctx, svc, 6)
		if got, _ := svc.Get(ctx, "caller-gw", sbOld.ID); got.State != sandbox.StateTerminated || got.TerminationReason == nil || *got.TerminationReason != sandbox.ReasonProvisioningFailed || !gw.revoked["sbx-"+sbOld.ID] {
			t.Fatalf("old daemon must fail provisioning_failed + revoke: %+v", got)
		}

		// Provisioning-phase gateway restart -> provisioning_failed.
		rt.onVerifyReady = func(_ context.Context, _ sandbox.ReadyExpectation) (daemonv1.ReadyResponse, error, bool) {
			gw.mu.Lock()
			gw.instanceID = "gw-inst-2"
			gw.mu.Unlock()
			return daemonv1.ReadyResponse{}, nil, false
		}
		sbDrift, _, _ := svc.Create(ctx, "caller-gw", "k-drift", sandbox.CreateRequest{Template: "codex-sandbox"})
		stepAndWait(ctx, svc, 6)
		if got, _ := svc.Get(ctx, "caller-gw", sbDrift.ID); got.State != sandbox.StateTerminated || got.TerminationReason == nil || *got.TerminationReason != sandbox.ReasonProvisioningFailed {
			t.Fatalf("provisioning drift must fail provisioning_failed: %+v", got)
		}

		// Post-Ready gateway restart does NOT kill live sandbox.
		rt.onVerifyReady = nil
		rt.onStreamExport = func(_ context.Context, _, _ string, _ []byte, _, _ time.Duration) (*sandbox.ExportStream, error, bool) {
			return &sandbox.ExportStream{ContentType: "multipart/mixed; boundary=b1", ExportFormat: daemonv1.ExportHeaderFormatV1, Source: daemonv1.SourceSandbox, Body: io.NopCloser(strings.NewReader("ok"))}, nil, true
		}
		sbLive, _, _ := svc.Create(ctx, "caller-gw", "k-live", sandbox.CreateRequest{Template: "codex-sandbox"})
		stepAndWait(ctx, svc, 4)
		gw.mu.Lock()
		gw.instanceID = "gw-inst-3"
		gw.mu.Unlock()
		clock.Advance(10 * time.Second)
		stepAndWait(ctx, svc, 3)
		if got, _ := svc.Get(ctx, "caller-gw", sbLive.ID); got.State != sandbox.StateReady || !got.ContentAvailable {
			t.Fatalf("post-Ready gateway restart must not kill sandbox: %+v", got)
		}
		expRes, err := svc.Export(ctx, sandbox.ExportParams{
			CallerID: "caller-gw", SandboxID: sbLive.ID,
			Request: []byte(`{"paths":["workspace"]}`),
		})
		if err != nil {
			t.Fatalf("Export after gateway restart failed: %v", err)
		}
		_ = expRes.Stream.Body.Close()
	})
}
