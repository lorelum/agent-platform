package sandbox_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite/sqlitetest"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

func internetDevTemplate(defaultNet string) sandbox.TemplateSpec {
	tmpl := defaultTemplate()
	tmpl.Name = "node24-dev"
	tmpl.DefaultNetwork = defaultNet
	return tmpl
}
func newB2Service(
	t *testing.T,
	store sandbox.Store,
	rt *fakeRuntime,
	gw sandbox.GatewayAuthorizer,
	gwIP string,
	internetEnabled bool,
	clock *fakeClock,
	callers []sandbox.CallerPolicy,
	templates []sandbox.TemplateSpec,
) *sandbox.Service {
	t.Helper()
	if templates == nil {
		templates = []sandbox.TemplateSpec{
			defaultTemplate(),
			gatewayCodexTemplate(),
			internetDevTemplate(sandbox.NetworkInternetGateway),
		}
	}
	svc, err := sandbox.New(store, rt, sandbox.Options{
		GlobalMaxActive:        8,
		GlobalMaxQueued:        16,
		Callers:                callers,
		Templates:              templates,
		InternetEnabled:        internetEnabled,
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

func TestSandboxB2FourModeAuthorizationMatrixAndDefaultTemplateReplay(t *testing.T) {
	ctx := context.Background()
	clock := newFakeClock(time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC))
	store, _ := sqlitetest.New(t)
	rt := newFakeRuntime(clock)
	gw := newFakeGateway("gw-b2-1")
	gwPolicy := &sandbox.CallerGatewayPolicy{Models: []string{"gpt-5.4"}, MaxRequests: 100, MaxConcurrent: 2}

	callers := []sandbox.CallerPolicy{
		{CallerID: "caller-none", MaxActive: 2, MaxQueued: 4},
		{CallerID: "caller-net", MaxActive: 2, MaxQueued: 4, AllowInternet: true},
		{CallerID: "caller-gw", MaxActive: 2, MaxQueued: 4, Gateway: gwPolicy},
		{CallerID: "caller-both", MaxActive: 2, MaxQueued: 4, AllowInternet: true, Gateway: gwPolicy},
	}

	// 1. Both deployment capabilities OFF: internet check precedes model check on internet-gateway;
	// template default internet-gateway still allows explicit downgrade to none.
	svcOff := newB2Service(t, store, rt, nil, "", false, clock, callers, nil)
	if _, _, err := svcOff.Create(ctx, "caller-both", "k-off-net", sandbox.CreateRequest{Template: "node24-dev", Network: strPtr(sandbox.NetworkInternet)}); !errors.Is(err, sandbox.ErrInternetCapabilityDisabled) {
		t.Fatalf("internet while disabled = %v, want ErrInternetCapabilityDisabled", err)
	}
	if _, _, err := svcOff.Create(ctx, "caller-none", "k-off-ngw", sandbox.CreateRequest{Template: "node24-dev"}); !errors.Is(err, sandbox.ErrInternetCapabilityDisabled) {
		t.Fatalf("internet-gateway while both disabled = %v, want ErrInternetCapabilityDisabled (internet gate first)", err)
	}
	if _, _, err := svcOff.Create(ctx, "caller-both", "k-off-gw", sandbox.CreateRequest{Template: "node24-dev", Network: strPtr(sandbox.NetworkGatewayOnly)}); !errors.Is(err, sandbox.ErrModelCapabilityDisabled) {
		t.Fatalf("gateway-only while model disabled = %v, want ErrModelCapabilityDisabled", err)
	}
	downSB, created, err := svcOff.Create(ctx, "caller-none", "k-explicit-downgrade", sandbox.CreateRequest{Template: "node24-dev", Network: strPtr(sandbox.NetworkNone)})
	if err != nil || !created || downSB.Network != sandbox.NetworkNone {
		t.Fatalf("explicit downgrade on internet-gateway template failed: %+v created=%v err=%v", downSB, created, err)
	}

	// 2. Internet ON, Gateway OFF: model check precedes caller permission on internet-gateway.
	svcNetOnly := newB2Service(t, store, rt, nil, "", true, clock, callers, nil)
	if _, _, err := svcNetOnly.Create(ctx, "caller-none", "k-netonly-ngw", sandbox.CreateRequest{Template: "node24-dev"}); !errors.Is(err, sandbox.ErrModelCapabilityDisabled) {
		t.Fatalf("internet-gateway with model disabled = %v, want ErrModelCapabilityDisabled", err)
	}
	capsNetOnly, err := svcNetOnly.Capabilities("caller-net")
	if err != nil || capsNetOnly.ModelCapabilityEnabled || !slices.Equal(capsNetOnly.AllowedNetworks, []string{sandbox.NetworkNone, sandbox.NetworkInternet}) {
		t.Fatalf("caller-net capabilities (gateway off) = %+v err=%v", capsNetOnly, err)
	}

	// 3. Both deployment capabilities ON: exact per-caller Capabilities and 403 separation.
	svcBoth := newB2Service(t, store, rt, gw, "203.0.113.82", true, clock, callers, nil)
	wantCaps := map[string]struct {
		model bool
		nets  []string
	}{
		"caller-none": {false, []string{sandbox.NetworkNone}},
		"caller-net":  {false, []string{sandbox.NetworkNone, sandbox.NetworkInternet}},
		"caller-gw":   {true, []string{sandbox.NetworkNone, sandbox.NetworkGatewayOnly}},
		"caller-both": {true, []string{sandbox.NetworkNone, sandbox.NetworkGatewayOnly, sandbox.NetworkInternet, sandbox.NetworkInternetGateway}},
	}
	for cid, want := range wantCaps {
		got, err := svcBoth.Capabilities(cid)
		if err != nil || got.ModelCapabilityEnabled != want.model || !slices.Equal(got.AllowedNetworks, want.nets) {
			t.Fatalf("Capabilities(%s) = %+v err=%v, want model=%v nets=%v", cid, got, err, want.model, want.nets)
		}
	}
	for _, tc := range []struct {
		cid string
		net string
	}{
		{"caller-none", sandbox.NetworkInternet},
		{"caller-none", sandbox.NetworkGatewayOnly},
		{"caller-none", sandbox.NetworkInternetGateway},
		{"caller-net", sandbox.NetworkGatewayOnly},
		{"caller-net", sandbox.NetworkInternetGateway},
		{"caller-gw", sandbox.NetworkInternet},
		{"caller-gw", sandbox.NetworkInternetGateway},
	} {
		if _, _, err := svcBoth.Create(ctx, tc.cid, "k-forbid-"+tc.cid+"-"+tc.net, sandbox.CreateRequest{Template: "node24-dev", Network: strPtr(tc.net)}); !errors.Is(err, sandbox.ErrCapabilityForbidden) {
			t.Fatalf("Create(%s, %s) = %v, want ErrCapabilityForbidden", tc.cid, tc.net, err)
		}
	}

	// The original default, not the current template or permissions, defines a replay.
	for _, original := range []string{sandbox.NetworkNone, sandbox.NetworkGatewayOnly} {
		start := func(mode string) *sandbox.Service {
			return newB2Service(t, store, rt, gw, "203.0.113.82", false, clock, callers, []sandbox.TemplateSpec{internetDevTemplate(mode)})
		}
		key := "legacy-" + original
		req := sandbox.CreateRequest{Template: "node24-dev"}
		first, created, err := start(original).Create(ctx, "caller-both", key, req)
		if err != nil || !created {
			t.Fatalf("initial %s: %v", original, err)
		}
		after := start(sandbox.NetworkInternetGateway)
		for _, explicit := range []*string{nil, &original} {
			req.Network = explicit
			got, created, err := after.Create(ctx, "caller-both", key, req)
			if err != nil || created || got.ID != first.ID || got.Network != original {
				t.Fatalf("%s replay after default change: %v, created=%v network=%s", original, err, created, got.Network)
			}
		}
		req.Network = strPtr(sandbox.NetworkInternetGateway)
		if _, _, err := after.Create(ctx, "caller-both", key, req); !errors.Is(err, sandbox.ErrIdempotencyConflict) {
			t.Fatalf("changed mode after %s: %v", original, err)
		}
	}
}

func TestSandboxB2InternetWithoutGatewayAndDualCapabilityLifecycle(t *testing.T) {
	ctx := context.Background()
	clock := newFakeClock(time.Date(2026, 12, 26, 1, 0, 0, 0, time.UTC))
	store, _ := sqlitetest.New(t)
	rt := newFakeRuntime(clock)

	var (
		gotSecretTok string
		gotPodSpec   sandbox.PodSpec
		lastCreds    *sandbox.GatewayExecCredentials
	)
	rt.onCreateSecret = func(ctx context.Context, sandboxID, creationID string, deadlineAt time.Time, gatewayToken string) (sandbox.CreateResult, bool) {
		gotSecretTok = gatewayToken
		return sandbox.CreateResult{}, false
	}
	rt.onCreatePod = func(ctx context.Context, spec sandbox.PodSpec) (sandbox.CreateResult, bool) {
		gotPodSpec = spec
		return sandbox.CreateResult{}, false
	}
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

	for _, withGateway := range []bool{false, true} {
		caller := sandbox.CallerPolicy{CallerID: "caller-net", MaxActive: 2, MaxQueued: 4, AllowInternet: true}
		mode, ip := sandbox.NetworkInternet, ""
		var auth sandbox.GatewayAuthorizer
		gw := newFakeGateway("gw-dual")
		if withGateway {
			mode, ip = sandbox.NetworkInternetGateway, "203.0.113.82"
			auth = gw
			caller.Gateway = &sandbox.CallerGatewayPolicy{Models: []string{"test-model"}, MaxRequests: 4, MaxConcurrent: 1}
		}
		svc := newB2Service(t, store, rt, auth, ip, true, clock, []sandbox.CallerPolicy{caller}, []sandbox.TemplateSpec{internetDevTemplate(mode)})
		sb, _, err := svc.Create(ctx, caller.CallerID, mode, sandbox.CreateRequest{Template: "node24-dev"})
		if err != nil {
			t.Fatal(err)
		}
		stepAndWait(ctx, svc, 4)
		view, err := svc.Get(ctx, caller.CallerID, sb.ID)
		if err != nil || view.State != sandbox.StateReady || gotPodSpec.Network != mode || gotPodSpec.GatewayClusterIP != ip || (gotSecretTok != "") != withGateway {
			t.Fatalf("%s provisioning: state=%s, err=%v", mode, view.State, err)
		}
		if _, _, err := svc.SubmitExec(ctx, caller.CallerID, sb.ID, "install", sandbox.ExecRequest{Argv: []string{"npm", "install"}}); err != nil || lastCreds != nil {
			t.Fatalf("%s plain exec: err=%v credentials=%v", mode, err, lastCreds != nil)
		}
		_, _, err = svc.SubmitExec(ctx, caller.CallerID, sb.ID, "agent", sandbox.ExecRequest{Argv: []string{"codex", "exec"}, InjectGateway: boolPtr(true)})
		if withGateway {
			if err != nil || gw.registerCalls != 1 || lastCreds == nil || lastCreds.Token != gotSecretTok {
				t.Fatalf("dual injection failed: %v", err)
			}
		} else if !errors.Is(err, sandbox.ErrInjectGatewayDisallowed) || lastCreds != nil {
			t.Fatalf("internet injection: %v", err)
		}
		if _, _, err := svc.Delete(ctx, caller.CallerID, sb.ID); err != nil {
			t.Fatal(err)
		}
		stepAndWait(ctx, svc, 4)
		row, err := store.GetSandboxInternal(ctx, sb.ID)
		if err != nil || row.State != sandbox.StateTerminated || gw.revoked["sbx-"+sb.ID] != withGateway {
			t.Fatalf("%s cleanup: %s %v", mode, row.State, err)
		}
	}
}

func TestSandboxB2RevocationAcrossQueueProvisioningFastPathAndReady(t *testing.T) {
	ctx := context.Background()
	clock := newFakeClock(time.Date(2026, 12, 26, 2, 0, 0, 0, time.UTC))
	store, _ := sqlitetest.New(t)
	rt := newFakeRuntime(clock)
	gw := newFakeGateway("gw-b2-rev")
	gwPolicy := &sandbox.CallerGatewayPolicy{Models: []string{"gpt-5.4"}, MaxRequests: 100, MaxConcurrent: 2}
	origCallers := []sandbox.CallerPolicy{{
		CallerID: "caller-both", MaxActive: 8, MaxQueued: 16, AllowInternet: true, Gateway: gwPolicy,
	}}
	tmpls := []sandbox.TemplateSpec{
		internetDevTemplate(sandbox.NetworkInternet),
		func() sandbox.TemplateSpec {
			tm := internetDevTemplate(sandbox.NetworkInternetGateway)
			tm.Name = "node24-dual"
			return tm
		}(),
	}

	rt.onSubmitExec = func(_ context.Context, _, _ string, req daemonv1.ExecRequest, _ *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error, bool) {
		nowStr := daemonv1.FormatTimestamp(clock.Now())
		clean := true
		zero := 0
		return daemonv1.ExecState{
			ExecID: req.ExecID, OpKey: req.OpKey, RequestFingerprint: req.RequestFingerprint,
			Status: daemonv1.ExecStatusSucceeded, Source: daemonv1.SourceSandbox,
			ExitCode: &zero, ReapClean: &clean, StartedAt: &nowStr, FinishedAt: &nowStr,
		}, http.StatusAccepted, nil, true
	}
	rt.onReadExecLogs = func(_ context.Context, _, _, _, stream string, offset, _ int64) (sandbox.ExecLogSlice, error, bool) {
		return sandbox.ExecLogSlice{
			Stream: stream, Offset: offset, NextOffset: offset + 2, TotalBytes: 2, EmittedBytes: 2,
			EOF: true, SliceSHA256: strings.Repeat("a", 64), Source: daemonv1.SourceSandbox, Data: []byte("ok"),
		}, nil, true
	}
	rt.onStreamExport = func(_ context.Context, _, _ string, _ daemonv1.ExportRequest, _, _ time.Duration) (*sandbox.ExportStream, error, bool) {
		return &sandbox.ExportStream{
			ContentType: "multipart/mixed; boundary=b2", ExportFormat: daemonv1.ExportHeaderFormatV1,
			Source: daemonv1.SourceSandbox, Body: io.NopCloser(strings.NewReader("ok")),
		}, nil, true
	}

	svcOn := newB2Service(t, store, rt, gw, "203.0.113.82", true, clock, origCallers, tmpls)

	// 1. Bring one internet-gateway sandbox to Ready and run one exec.
	readySB, _, err := svcOn.Create(ctx, "caller-both", "k-rev-ready", sandbox.CreateRequest{Template: "node24-dual"})
	if err != nil {
		t.Fatal(err)
	}
	stepAndWait(ctx, svcOn, 4)
	injected := sandbox.ExecRequest{Argv: []string{"true"}, InjectGateway: boolPtr(true)}
	readyExec, _, err := svcOn.SubmitExec(ctx, "caller-both", readySB.ID, "op-before-rev", injected)
	if err != nil {
		t.Fatal(err)
	}

	// 3. Provisioning internet-gateway sandbox WITH PodOp=succeeded (Pod Running, VerifyReady blocked before restart).

	rt.onVerifyReady = func(_ context.Context, exp sandbox.ReadyExpectation) (daemonv1.ReadyResponse, error, bool) {

		return daemonv1.ReadyResponse{}, sandbox.ErrRuntimeDaemonUnreachable, true
	}
	provLivePodSB, _, err := svcOn.Create(ctx, "caller-both", "k-rev-livepod", sandbox.CreateRequest{Template: "node24-dual"})
	if err != nil {
		t.Fatal(err)
	}
	stepAndWait(ctx, svcOn, 2)
	liveRow, _ := store.GetSandboxInternal(ctx, provLivePodSB.ID)
	if liveRow.State != sandbox.StateProvisioning || liveRow.PodOp != sandbox.OpSucceeded || liveRow.PodUID == "" {
		t.Fatalf("expected provisioning with PodOp=succeeded, got %+v", liveRow)
	}

	// 4. Provisioning internet sandbox WITH PodOp=unknown whose Pod already exists and died with OOMKilled!
	provOOMSB, _, err := svcOn.Create(ctx, "caller-both", "k-rev-oom", sandbox.CreateRequest{Template: "node24-dev"})
	if err != nil {
		t.Fatal(err)
	}
	rt.onCreatePod = func(_ context.Context, spec sandbox.PodSpec) (sandbox.CreateResult, bool) {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		rt.pods[spec.SandboxID] = sandbox.ObservedPod{
			Exists: true, Name: "sbx-" + spec.SandboxID, UID: "pod-uid-oom-orig",
			IP: "203.0.113.99", Phase: sandbox.PodPhaseFailed, Owned: true, CreationID: spec.CreationID,
			ContainerTerminated: true, ExitCode: 137, TerminationReason: "OOMKilled",
			FinishedAt: clock.Now(),
		}
		return sandbox.CreateResult{Name: "sbx-" + spec.SandboxID, Outcome: sandbox.OpUnknown, Err: errors.New("apiserver timeout")}, true
	}
	rt.onGetPod = func(_ context.Context, sandboxID string, _ bool) (sandbox.ObservedPod, error, bool) {
		if sandboxID == provOOMSB.ID {
			return sandbox.ObservedPod{}, errors.New("simulated crash before post-unknown get"), true
		}
		return sandbox.ObservedPod{}, nil, false
	}
	stepAndWait(ctx, svcOn, 1)
	rt.onCreatePod = nil
	rt.onGetPod = nil
	oomBefore, _ := store.GetSandboxInternal(ctx, provOOMSB.ID)
	if oomBefore.State != sandbox.StateProvisioning || oomBefore.PodOp != sandbox.OpUnknown {
		t.Fatalf("expected provisioning with PodOp=unknown for OOM test, got state=%s podOp=%s", oomBefore.State, oomBefore.PodOp)
	}

	// Claim just before restart: another Step would create the Pod and invalidate this case.
	provPrePodSB, _, err := svcOn.Create(ctx, "caller-both", "k-rev-prepod", sandbox.CreateRequest{Template: "node24-dev"})
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := store.ClaimNextQueuedSandbox(ctx, clock.Now(), 16, func(string, string) sandbox.DequeueDecision {
		return sandbox.DequeueDecision{Authorized: true, MaxActive: 16}
	}); err != nil || !claimed {
		t.Fatal(err)
	}
	if row, err := store.GetSandboxInternal(ctx, provPrePodSB.ID); err != nil || row.State != sandbox.StateProvisioning || row.PodOp != sandbox.OpNeverStarted || row.SecretOp != sandbox.OpNeverStarted {
		t.Fatalf("invalid pre-Pod fixture: %s %s %s %v", row.State, row.SecretOp, row.PodOp, err)
	}
	// 5. Queued internet sandbox that must NOT dequeue after internet is disabled.
	queuedNetSB, _, err := svcOn.Create(ctx, "caller-both", "k-rev-queued", sandbox.CreateRequest{Template: "node24-dev", QueueTimeoutSeconds: intPtr(20)})
	if err != nil {
		t.Fatal(err)
	}

	// Restart CP with internet capability DISABLED (and VerifyReady unblocked to prove live Pod still cannot enter Ready!).

	rt.onVerifyReady = nil
	createsBeforeRestart := rt.secretCreates + rt.podCreates
	svcDisabled := newB2Service(t, store, rt, gw, "203.0.113.82", false, clock, origCallers, tmpls)

	stepAndWait(ctx, svcDisabled, 6)

	// Pre-Pod provisioning sandbox terminated WITHOUT creating any Secret or Pod.
	if got := rt.secretCreates + rt.podCreates; got != createsBeforeRestart {
		t.Fatalf("revoked pre-Pod sandbox must not create Secret/Pod: before=%d after=%d", createsBeforeRestart, got)
	}
	if row, _ := store.GetSandboxInternal(ctx, provPrePodSB.ID); row.State != sandbox.StateTerminated || row.TerminationReason != sandbox.ReasonProvisioningFailed {
		t.Fatalf("pre-Pod revoked sandbox = state:%s reason:%s, want terminated/provisioning_failed", row.State, row.TerminationReason)
	}

	// Live-Pod provisioning internet-gateway sandbox did NOT enter Ready, preserved PodUID, failed provisioning, and revoked gateway auth!
	if row, _ := store.GetSandboxInternal(ctx, provLivePodSB.ID); row.State != sandbox.StateTerminated ||
		row.ReadyAt != "" || row.PodUID != liveRow.PodUID || row.TerminationReason != sandbox.ReasonProvisioningFailed || !gw.revoked["sbx-"+provLivePodSB.ID] {
		t.Fatalf("live-Pod revoked sandbox = %+v revoked=%v", row, gw.revoked["sbx-"+provLivePodSB.ID])
	}

	// OOMKilled PodOp=unknown sandbox preserved original PodUID AND OOMKilled attribution (NOT overwritten by provisioning_failed)!
	if row, _ := store.GetSandboxInternal(ctx, provOOMSB.ID); row.State != sandbox.StateTerminated ||
		row.PodUID != "pod-uid-oom-orig" || row.TerminationReason != sandbox.ReasonOOMKilled {
		t.Fatalf("OOM PodOp=unknown revoked sandbox = state:%s uid:%s reason:%s, want terminated/pod-uid-oom-orig/oom_killed", row.State, row.PodUID, row.TerminationReason)
	}

	// Queued internet sandbox stayed queued until queue timeout.
	if row, _ := store.GetSandboxInternal(ctx, queuedNetSB.ID); row.State != sandbox.StateQueued {
		t.Fatalf("queued internet sandbox must not dequeue when disabled, got %s", row.State)
	}
	clock.Advance(25 * time.Second)
	stepAndWait(ctx, svcDisabled, 2)
	if row, _ := store.GetSandboxInternal(ctx, queuedNetSB.ID); row.State != sandbox.StateCancelled || row.TerminationReason != sandbox.ReasonQueueTimeout {
		t.Fatalf("expired queued internet sandbox = state:%s reason:%s", row.State, row.TerminationReason)
	}

	revoked := origCallers[0]
	revoked.AllowInternet = false
	svcRevoked := newB2Service(t, store, rt, gw, "203.0.113.82", true, clock, []sandbox.CallerPolicy{revoked}, tmpls)
	for _, tc := range []struct {
		svc  *sandbox.Service
		want error
	}{
		{svcDisabled, sandbox.ErrInternetCapabilityDisabled},
		{svcRevoked, sandbox.ErrCapabilityForbidden},
	} {
		got, created, err := tc.svc.SubmitExec(ctx, "caller-both", readySB.ID, "op-before-rev", injected)
		if err != nil || created || got.ExecID != readyExec.ExecID {
			t.Fatalf("replay after revocation: id=%s created=%v err=%v", got.ExecID, created, err)
		}
		if _, _, err := tc.svc.SubmitExec(ctx, "caller-both", readySB.ID, "op-after-rev", injected); !errors.Is(err, tc.want) {
			t.Fatalf("new injection: got %v, want %v", err, tc.want)
		}
	}

	// Already-Ready sandbox stays Ready (no auto-cut) and logs/export/delete all continue working cleanly.
	if view, err := svcDisabled.Get(ctx, "caller-both", readySB.ID); err != nil || view.State != sandbox.StateReady {
		t.Fatalf("already-Ready sandbox must stay Ready after internet disabled: %+v err=%v", view, err)
	}
	if _, err := svcDisabled.ReadExecLogs(ctx, "caller-both", readySB.ID, readyExec.ExecID, daemonv1.LogStreamStdout, 0, 1024); err != nil {
		t.Fatalf("ReadExecLogs on already-Ready sandbox blocked after internet disabled: %v", err)
	}
	exp, err := svcDisabled.Export(ctx, sandbox.ExportParams{
		CallerID: "caller-both", SandboxID: readySB.ID,
		Request: daemonv1.ExportRequest{Paths: []string{"workspace"}},
	})
	if err != nil {
		t.Fatalf("Export on already-Ready sandbox blocked after internet disabled: %v", err)
	}
	_ = exp.Stream.Body.Close()
	if _, _, err := svcDisabled.Delete(ctx, "caller-both", readySB.ID); err != nil {
		t.Fatalf("Delete on already-Ready sandbox failed: %v", err)
	}
	stepAndWait(ctx, svcDisabled, 4)
	if row, _ := store.GetSandboxInternal(ctx, readySB.ID); row.State != sandbox.StateTerminated || !gw.revoked["sbx-"+readySB.ID] {
		t.Fatalf("Delete cleanup on already-Ready sandbox failed: state=%s revoked=%v", row.State, gw.revoked["sbx-"+readySB.ID])
	}
}
