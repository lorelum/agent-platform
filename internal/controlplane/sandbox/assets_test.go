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

	// 5. Submit an exec on A so A has persisted execution history.
	rt.onSubmitExec = func(_ context.Context, _, _ string, req daemonv1.ExecRequest, _ *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error, bool) {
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
	if err != nil || !createdExec {
		t.Fatalf("submit exec on A: created=%v err=%v", createdExec, err)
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
