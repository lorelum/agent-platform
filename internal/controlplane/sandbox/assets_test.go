package sandbox_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite/sqlitetest"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

func TestSandboxOnlineAssetSnapshotIsolationAndPodInputs(t *testing.T) {
	ctx := context.Background()
	store, _ := sqlitetest.New(t)
	clock := newFakeClock(time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC))
	rt := newFakeRuntime(clock)
	setCallers(t, store, []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 4, MaxQueued: 8}})

	svc, err := sandbox.New(store, rt, sandbox.Options{
		GlobalMaxActive: 4,
		GlobalMaxQueued: 8,
		Now:             clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}

	const (
		imgV1    = "registry.example.internal/sandbox/app@sha256:1111111111111111111111111111111111111111111111111111111111111111"
		imgV2    = "registry.example.internal/sandbox/app@sha256:3333333333333333333333333333333333333333333333333333333333333333"
		daemonV1 = "registry.example.internal/ap/ap-sandbox-daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222"
		daemonV2 = "registry.example.internal/ap/ap-sandbox-daemon@sha256:4444444444444444444444444444444444444444444444444444444444444444"
	)

	if _, err := svc.PutDaemon(ctx, daemonV1, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateManagedTemplate(ctx, sandbox.ManagedTemplate{
		Name:            "app",
		Platform:        sandbox.PlatformLinuxAMD64,
		ImageDigest:     imgV1,
		UID:             1000,
		GID:             1000,
		DefaultWorkdir:  sandbox.DefaultWorkdir,
		DefaultNetwork:  sandbox.NetworkNone,
		ResourceProfile: sandbox.ResourceProfileStandard,
		DefaultEnv:      map[string]string{"VER": "1"},
		Enabled:         true,
	}); err != nil {
		t.Fatal(err)
	}

	// Capture actual PodSpec inputs delivered to Kubernetes runtime per sandbox ID.
	podSpecs := make(map[string]sandbox.PodSpec)
	rt.onCreatePod = func(_ context.Context, spec sandbox.PodSpec) (sandbox.CreateResult, bool) {
		podSpecs[spec.SandboxID] = spec
		return sandbox.CreateResult{}, false
	}

	// 1. Queue sandbox A under (imgV1, daemonV1, uid=1000, env VER=1).
	sbA, createdA, err := svc.Create(ctx, "caller-a", "ck-a", sandbox.CreateRequest{Template: "app"})
	if err != nil || !createdA || sbA.State != sandbox.StateQueued {
		t.Fatalf("create A: created=%v state=%s err=%v", createdA, sbA.State, err)
	}

	// 2. While A is still queued, upgrade both the template and the unified daemon.
	newImg := imgV2
	newUID, newGID := int64(2000), int64(2000)
	newEnv := map[string]string{"VER": "2"}
	if _, err := svc.UpdateManagedTemplate(ctx, "app", sandbox.TemplatePatch{
		Revision:    1,
		ImageDigest: &newImg,
		UID:         &newUID,
		GID:         &newGID,
		DefaultEnv:  &newEnv,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PutDaemon(ctx, daemonV2, 1); err != nil {
		t.Fatal(err)
	}

	// 3. Create sandbox B under the updated combination (imgV2, daemonV2, uid=2000, env VER=2).
	sbB, createdB, err := svc.Create(ctx, "caller-a", "ck-b", sandbox.CreateRequest{Template: "app"})
	if err != nil || !createdB {
		t.Fatalf("create B: created=%v err=%v", createdB, err)
	}

	// 4. Drive both A and B through provisioning -> ready and inspect actual PodSpec inputs.
	stepAndWait(ctx, svc, 6)
	specA, okA := podSpecs[sbA.ID]
	specB, okB := podSpecs[sbB.ID]
	if !okA || !okB {
		t.Fatalf("missing PodSpec capture: okA=%v okB=%v", okA, okB)
	}
	if specA.TemplateImage != imgV1 || specA.DaemonImage != daemonV1 || specA.UID != 1000 || specA.GID != 1000 || specA.TemplateEnv["VER"] != "1" {
		t.Fatalf("sandbox A must keep original snapshot inputs, got %+v", specA)
	}
	if specB.TemplateImage != imgV2 || specB.DaemonImage != daemonV2 || specB.UID != 2000 || specB.GID != 2000 || specB.TemplateEnv["VER"] != "2" {
		t.Fatalf("sandbox B must use updated snapshot inputs, got %+v", specB)
	}

	// 5. Submit an exec on A with omitted cwd -> resolves to frozen template defaultWorkdir (/work).
	var gotExecCwd string
	rt.onSubmitExec = func(_ context.Context, _, _ string, req daemonv1.ExecRequest, _ *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error, bool) {
		gotExecCwd = req.Cwd
		started := daemonv1.FormatTimestamp(clock.Now())
		finished := daemonv1.FormatTimestamp(clock.Now().Add(time.Second))
		exitZero := 0
		return daemonv1.ExecState{
			ExecID: req.ExecID, OpKey: req.OpKey, RequestFingerprint: req.RequestFingerprint,
			Status: daemonv1.ExecStatusSucceeded, Source: daemonv1.SourceSandbox,
			ExitCode: &exitZero, StartedAt: &started, FinishedAt: &finished,
		}, http.StatusAccepted, nil, true
	}
	execA, createdExec, err := svc.SubmitExec(ctx, "caller-a", sbA.ID, "exec-a-1", sandbox.ExecRequest{Argv: []string{"true"}})
	if err != nil || !createdExec || gotExecCwd != "/work" {
		t.Fatalf("submit exec on A: created=%v cwd=%q err=%v", createdExec, gotExecCwd, err)
	}

	// 6. Disable template: new createKeys are rejected, old createKey replays without re-dispatch,
	//    and historical snapshot + exec history remain readable.
	disabled := false
	if _, err := svc.UpdateManagedTemplate(ctx, "app", sandbox.TemplatePatch{Revision: 2, Enabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.Create(ctx, "caller-a", "ck-after-disable", sandbox.CreateRequest{Template: "app"}); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("new create after disable got %v, want ErrNotFound", err)
	}
	replayedA, createdReplay, err := svc.Create(ctx, "caller-a", "ck-a", sandbox.CreateRequest{Template: "app"})
	if err != nil || createdReplay || replayedA.ID != sbA.ID || replayedA.TemplateSnapshot.ImageDigest != imgV1 || replayedA.TemplateSnapshot.DaemonImageDigest != daemonV1 {
		t.Fatalf("replay after disable broken: created=%v view=%+v err=%v", createdReplay, replayedA, err)
	}
	if rt.podCreates != 2 {
		t.Fatalf("replay must not trigger extra pod dispatch, podCreates=%d", rt.podCreates)
	}
	execPage, err := svc.ListExecs(ctx, "caller-a", sbA.ID, 10, "")
	if err != nil || len(execPage.Items) != 1 || execPage.Items[0].ExecID != execA.ExecID {
		t.Fatalf("exec history unreadable after template disable: %+v err=%v", execPage, err)
	}
}

func TestSandboxTimeLimitsTightBoundsCapabilitiesAndNegotiation(t *testing.T) {
	ctx := context.Background()
	store, _ := sqlitetest.New(t)
	clock := newFakeClock(time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC))
	rt := newFakeRuntime(clock)
	setCallers(t, store, []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 2, MaxQueued: 4}})
	setAssets(t, store, []sandbox.TemplateSpec{defaultTemplate()})

	// Accept a long-TTL sandbox under default 7200/3600 limits first to test replay after tightening.
	svcDefault, err := sandbox.New(store, rt, sandbox.Options{GlobalMaxActive: 2, GlobalMaxQueued: 4, Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	longSB, created, err := svcDefault.Create(ctx, "caller-a", "ck-long-before-tighten", sandbox.CreateRequest{
		Template:   defaultTemplate().Name,
		TTLSeconds: intPtr(3600),
	})
	if err != nil || !created {
		t.Fatalf("create under default limits: created=%v err=%v", created, err)
	}

	// Restart with tightened 1800/600 deployment caps.
	svcTight, err := sandbox.New(store, rt, sandbox.Options{
		GlobalMaxActive: 2,
		GlobalMaxQueued: 4,
		TimeLimits:      sandbox.TimeLimits{MaxTTLSeconds: 1800, MaxExecTimeoutSeconds: 600},
		Now:             clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Capabilities reflect tightened deployment caps while preserving request defaults & minimums.
	caps, err := svcTight.Capabilities(ctx, "caller-a")
	if err != nil {
		t.Fatal(err)
	}
	if caps.Limits.TTLSeconds != (sandbox.RangeLimit{Default: 1800, Min: 60, Max: 1800}) ||
		caps.Limits.ExecTimeoutSeconds != (sandbox.RangeLimit{Default: 300, Min: 1, Max: 600}) {
		t.Fatalf("unexpected tight capabilities limits: %+v", caps.Limits)
	}

	// Existing createKey accepted before tightening still replays cleanly.
	replayed, isNew, err := svcTight.Create(ctx, "caller-a", "ck-long-before-tighten", sandbox.CreateRequest{
		Template:   defaultTemplate().Name,
		TTLSeconds: intPtr(3600),
	})
	if err != nil || isNew || replayed.ID != longSB.ID {
		t.Fatalf("replay after tightening broken: isNew=%v id=%s err=%v", isNew, replayed.ID, err)
	}

	// New createKey exceeding 1800 is rejected; 1800 is accepted.
	if _, _, err := svcTight.Create(ctx, "caller-a", "ck-too-long", sandbox.CreateRequest{
		Template:   defaultTemplate().Name,
		TTLSeconds: intPtr(1801),
	}); !errors.Is(err, sandbox.ErrInvalidArgument) {
		t.Fatalf("ttl 1801 under 1800 cap got %v, want ErrInvalidArgument", err)
	}
	tightSB, isNew, err := svcTight.Create(ctx, "caller-a", "ck-tight-ok", sandbox.CreateRequest{
		Template:   defaultTemplate().Name,
		TTLSeconds: intPtr(1800),
	})
	if err != nil || !isNew {
		t.Fatalf("ttl 1800 under 1800 cap: isNew=%v err=%v", isNew, err)
	}

	// Drive to ready (daemon advertises 25200 or legacy 3600 -> negotiated cap must be min(600, daemon) == 600).
	stepAndWait(ctx, svcTight, 5)
	readyView, err := svcTight.Get(ctx, "caller-a", tightSB.ID)
	if err != nil || readyView.State != sandbox.StateReady || readyView.ExecMaxTimeoutSeconds == nil || *readyView.ExecMaxTimeoutSeconds != 600 {
		t.Fatalf("unexpected negotiated execMaxTimeoutSeconds: %+v err=%v", readyView, err)
	}
	if _, _, err := svcTight.SubmitExec(ctx, "caller-a", tightSB.ID, "exec-over", sandbox.ExecRequest{
		Argv:           []string{"true"},
		TimeoutSeconds: intPtr(601),
	}); !errors.Is(err, sandbox.ErrInvalidArgument) {
		t.Fatalf("exec timeout 601 under 600 cap got %v, want ErrInvalidArgument", err)
	}
	rt.onSubmitExec = func(_ context.Context, _, _ string, req daemonv1.ExecRequest, _ *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error, bool) {
		started := daemonv1.FormatTimestamp(clock.Now())
		return daemonv1.ExecState{
			ExecID: req.ExecID, OpKey: req.OpKey, RequestFingerprint: req.RequestFingerprint,
			Status: daemonv1.ExecStatusRunning, Source: daemonv1.SourceSandbox, StartedAt: &started,
		}, http.StatusAccepted, nil, true
	}
	if _, createdExec, err := svcTight.SubmitExec(ctx, "caller-a", tightSB.ID, "exec-at-cap", sandbox.ExecRequest{
		Argv:           []string{"true"},
		TimeoutSeconds: intPtr(600),
	}); err != nil || !createdExec {
		t.Fatalf("exec timeout 600 under 600 cap failed: created=%v err=%v", createdExec, err)
	}
}
