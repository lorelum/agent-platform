package sandbox_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite/sqlitetest"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

func createReadySandbox(t *testing.T, svc *sandbox.Service, callerID, createKey string) sandbox.SandboxView {
	t.Helper()
	ctx := context.Background()
	view, created, err := svc.Create(ctx, callerID, createKey, sandbox.CreateRequest{Template: "ubuntu-node-offline"})
	if err != nil || !created {
		t.Fatalf("create sandbox failed: created=%v err=%v", created, err)
	}
	for range 6 {
		svc.Step(ctx)
		svc.WaitIdle()
		cur, err := svc.Get(ctx, callerID, view.ID)
		if err == nil && cur.State == sandbox.StateReady {
			return cur
		}
	}
	cur, _ := svc.Get(ctx, callerID, view.ID)
	t.Fatalf("sandbox did not reach ready, state=%s", cur.State)
	return cur
}

type failCommitStore struct {
	sandbox.Store
	failCommit atomic.Bool
	failFence  atomic.Bool
}

func (s *failCommitStore) CompleteUploadCommitted(ctx context.Context, sandboxID, uploadKey, attemptID string, receipt daemonv1.UploadState, clearFence bool, now time.Time) (bool, error) {
	if s.failCommit.Swap(false) {
		return false, errors.New("injected sqlite commit failure")
	}
	return s.Store.CompleteUploadCommitted(ctx, sandboxID, uploadKey, attemptID, receipt, clearFence, now)
}

func (s *failCommitStore) MarkUploadUnknownAndFence(ctx context.Context, sandboxID, uploadKey, attemptID string, now time.Time) (bool, error) {
	if s.failFence.Swap(false) {
		return false, errors.New("injected sqlite fence failure")
	}
	return s.Store.MarkUploadUnknownAndFence(ctx, sandboxID, uploadKey, attemptID, now)
}

func TestUploadBackgroundRecoveryWithoutPollingAndFenceAbsentArbitration(t *testing.T) {
	ctx := context.Background()
	baseStore, _ := sqlitetest.New(t)
	store := &failCommitStore{Store: baseStore}
	clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	rt := newFakeRuntime(clock)

	svc, err := sandbox.New(store, rt, sandbox.Options{
		GlobalMaxActive: 4,
		GlobalMaxQueued: 4,
		Callers:         []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 2, MaxQueued: 2}},
		Templates:       []sandbox.TemplateSpec{defaultTemplate()},
		Now:             clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	sb := createReadySandbox(t, svc, "caller-a", "ck-rec-1")
	sha := strings.Repeat("a", 64)

	// Scenario A: Daemon returns 201 committed, BOTH CompleteUploadCommitted AND fallback
	// MarkUploadUnknownAndFence fail in the same process -> orphaned starting row is still
	// recovered on next Step() WITHOUT waiting 5s ready gate or GET polling!
	committedAt := daemonv1.FormatTimestamp(clock.Now())
	daemonReceipt := daemonv1.UploadState{
		UploadKey: "up-db-fail", Mode: daemonv1.UploadModeFile, Target: "/work/workspace/a.txt",
		ContentSHA256: sha, Status: daemonv1.UploadStatusCommitted, Source: daemonv1.SourceSandbox,
		CompressedBytes: 5, UncompressedBytes: 5, EntryCount: 1, CommittedAt: &committedAt,
	}
	rt.mu.Lock()
	rt.onStreamUpload = func(_ context.Context, _ sandbox.UploadStreamRequest) (daemonv1.UploadState, int, error, bool) {
		return daemonReceipt, http.StatusCreated, nil, true
	}
	rt.onGetUpload = func(_ context.Context, _, _, key string, _ bool) (daemonv1.UploadState, error, bool) {
		if key == "up-db-fail" {
			return daemonReceipt, nil, true
		}
		return daemonv1.UploadState{}, &sandbox.DaemonAPIError{
			StatusCode: http.StatusNotFound,
			Body:       daemonv1.ErrorResponse{Code: daemonv1.ErrCodeUploadNotFound, Message: "not found"},
		}, true
	}
	rt.mu.Unlock()

	store.failCommit.Store(true)
	store.failFence.Store(true)
	_, _, err = svc.Upload(ctx, sandbox.UploadParams{
		CallerID: "caller-a", SandboxID: sb.ID, UploadKey: "up-db-fail",
		Mode: daemonv1.UploadModeFile, Target: "/work/workspace/a.txt",
		ContentSHA256: sha, ContentType: daemonv1.ContentTypeOctetStream, Body: strings.NewReader("hello"),
	})
	if !errors.Is(err, sandbox.ErrOperationUnknown) {
		t.Fatalf("expected ErrOperationUnknown on DB commit failure, got %v", err)
	}

	// Step immediately (clock NOT advanced 5s!): reconciler must not be blocked by 5s ready gate.
	svc.Step(ctx)
	svc.WaitIdle()

	got, err := svc.GetUploadByKey(ctx, "caller-a", sb.ID, "up-db-fail")
	if err != nil || got.Status != sandbox.UploadStatusCommitted || got.CompressedBytes != 5 || !got.ContentAvailable {
		t.Fatalf("expected background recovery to commit orphaned starting upload, got %+v err=%v", got, err)
	}
	sbAfter, _ := svc.Get(ctx, "caller-a", sb.ID)
	if sbAfter.WriteFenced {
		t.Fatal("expected writeFenced cleared after committed recovery")
	}

	// Scenario B: Dispatch disconnect -> daemon returns exact 404 UPLOAD_NOT_FOUND ->
	// CP calls fence-absent -> {existed:false, fenced:true} -> synthesizes failed + UPLOAD_NOT_RECEIVED.
	var fenceCalls atomic.Int32
	rt.mu.Lock()
	rt.onStreamUpload = func(_ context.Context, _ sandbox.UploadStreamRequest) (daemonv1.UploadState, int, error, bool) {
		return daemonv1.UploadState{}, 0, sandbox.ErrRuntimeDaemonUnreachable, true
	}
	rt.onFenceUploadAbsent = func(_ context.Context, _, _, key string, _ bool) (daemonv1.UploadFenceAbsentResponse, error, bool) {
		fenceCalls.Add(1)
		return daemonv1.UploadFenceAbsentResponse{Existed: false, Fenced: true}, nil, true
	}
	rt.mu.Unlock()

	_, _, err = svc.Upload(ctx, sandbox.UploadParams{
		CallerID: "caller-a", SandboxID: sb.ID, UploadKey: "up-never-arrived",
		Mode: daemonv1.UploadModeFile, Target: "/work/workspace/b.txt",
		ContentSHA256: sha, ContentType: daemonv1.ContentTypeOctetStream, Body: strings.NewReader("hello"),
	})
	if !errors.Is(err, sandbox.ErrOperationUnknown) {
		t.Fatalf("expected ErrOperationUnknown on disconnect, got %v", err)
	}
	// While fenced, export MUST be rejected with ErrWriteFenced.
	if _, expErr := svc.Export(ctx, sandbox.ExportParams{
		CallerID: "caller-a", SandboxID: sb.ID,
		Request: daemonv1.ExportRequest{Paths: []string{"workspace"}, Format: daemonv1.ExportFormatTarGzip},
	}); !errors.Is(expErr, sandbox.ErrWriteFenced) {
		t.Fatalf("expected ErrWriteFenced for export while upload unknown, got %v", expErr)
	}

	svc.Step(ctx)
	svc.WaitIdle()
	if fenceCalls.Load() != 1 {
		t.Fatalf("expected 1 fence-absent call, got %d", fenceCalls.Load())
	}
	gotAbsent, err := svc.GetUploadByKey(ctx, "caller-a", sb.ID, "up-never-arrived")
	if err != nil || gotAbsent.Status != sandbox.UploadStatusFailed || gotAbsent.ErrorCode == nil || *gotAbsent.ErrorCode != sandbox.UploadErrorNotReceived {
		t.Fatalf("expected failed UPLOAD_NOT_RECEIVED, got %+v err=%v", gotAbsent, err)
	}
	// Re-submitting failed key must return ErrUploadKeyFailed.
	if _, _, err := svc.Upload(ctx, sandbox.UploadParams{
		CallerID: "caller-a", SandboxID: sb.ID, UploadKey: "up-never-arrived",
		Mode: daemonv1.UploadModeFile, Target: "/work/workspace/b.txt",
		ContentSHA256: sha, ContentType: daemonv1.ContentTypeOctetStream, Body: strings.NewReader("hello"),
	}); !errors.Is(err, sandbox.ErrUploadKeyFailed) {
		t.Fatalf("expected ErrUploadKeyFailed on retry of failed key, got %v", err)
	}
}

func TestOldDaemonGeneric404NeverFencesAbsentAndReclaimsOnConvergeDeadline(t *testing.T) {
	ctx := context.Background()
	store, _ := sqlitetest.New(t)
	clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	rt := newFakeRuntime(clock)

	svc, err := sandbox.New(store, rt, sandbox.Options{
		GlobalMaxActive: 4,
		GlobalMaxQueued: 4,
		Callers:         []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 2, MaxQueued: 2}},
		Templates:       []sandbox.TemplateSpec{defaultTemplate()},
		Now:             clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	sb := createReadySandbox(t, svc, "caller-a", "ck-old-daemon")
	sha := strings.Repeat("b", 64)

	var fenceCalls atomic.Int32
	rt.mu.Lock()
	rt.onStreamUpload = func(_ context.Context, _ sandbox.UploadStreamRequest) (daemonv1.UploadState, int, error, bool) {
		// Older A2 daemon without A4 route returns generic 404 NOT_FOUND.
		return daemonv1.UploadState{}, http.StatusNotFound, &sandbox.DaemonAPIError{
			StatusCode: http.StatusNotFound,
			Body:       daemonv1.ErrorResponse{Code: daemonv1.ErrCodeNotFound, Message: "endpoint not found"},
		}, true
	}
	rt.onGetUpload = func(_ context.Context, _, _, _ string, _ bool) (daemonv1.UploadState, error, bool) {
		return daemonv1.UploadState{}, &sandbox.DaemonAPIError{
			StatusCode: http.StatusNotFound,
			Body:       daemonv1.ErrorResponse{Code: daemonv1.ErrCodeNotFound, Message: "endpoint not found"},
		}, true
	}
	rt.onFenceUploadAbsent = func(_ context.Context, _, _, _ string, _ bool) (daemonv1.UploadFenceAbsentResponse, error, bool) {
		fenceCalls.Add(1)
		return daemonv1.UploadFenceAbsentResponse{Existed: false, Fenced: true}, nil, true
	}
	rt.mu.Unlock()

	_, _, err = svc.Upload(ctx, sandbox.UploadParams{
		CallerID: "caller-a", SandboxID: sb.ID, UploadKey: "up-old",
		Mode: daemonv1.UploadModeFile, Target: "/work/workspace/f.txt",
		ContentSHA256: sha, ContentType: daemonv1.ContentTypeOctetStream, Body: strings.NewReader("x"),
	})
	if !errors.Is(err, sandbox.ErrOperationUnknown) {
		t.Fatalf("expected ErrOperationUnknown for generic 404 NOT_FOUND, got %v", err)
	}

	// Reconcile before uploadDeadlineAt+30s: must NEVER call fence-absent and must stay unknown.
	svc.Step(ctx)
	svc.WaitIdle()
	if fenceCalls.Load() != 0 {
		t.Fatalf("generic 404 NOT_FOUND must NEVER trigger fence-absent, got %d calls", fenceCalls.Load())
	}
	rec, _ := svc.GetUploadByKey(ctx, "caller-a", sb.ID, "up-old")
	if rec.Status != sandbox.UploadStatusUnknown {
		t.Fatalf("expected upload to stay unknown, got %+v", rec)
	}

	// Even if K8s GetPod returns a transient error at uploadDeadlineAt+30s, convergence deadline MUST reclaim!
	rt.mu.Lock()
	rt.onGetPod = func(_ context.Context, _ string, _ bool) (sandbox.ObservedPod, error, bool) {
		return sandbox.ObservedPod{}, errors.New("transient k8s apiserver error"), true
	}
	rt.mu.Unlock()
	clock.Advance(150 * time.Second) // file upload timeout 120s + 30s grace
	svc.Step(ctx)
	svc.WaitIdle()

	sbNow, _ := svc.Get(ctx, "caller-a", sb.ID)
	if sbNow.State != sandbox.StateTerminating || sbNow.TerminationReason == nil || *sbNow.TerminationReason != sandbox.ReasonWriteFenceTimeout {
		t.Fatalf("expected terminating(write_fence_timeout) past converge deadline despite K8s error, got %+v", sbNow)
	}
}

func TestStartingBusyVsRestartWriteFencedAndDeletePodLossCleanup(t *testing.T) {
	ctx := context.Background()
	store, _ := sqlitetest.New(t)
	clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	rt := newFakeRuntime(clock)

	svc, err := sandbox.New(store, rt, sandbox.Options{
		GlobalMaxActive: 4,
		GlobalMaxQueued: 4,
		Callers:         []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 2, MaxQueued: 2}},
		Templates:       []sandbox.TemplateSpec{defaultTemplate()},
		Now:             clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	sb := createReadySandbox(t, svc, "caller-a", "ck-compete")
	sha := strings.Repeat("c", 64)

	startedCh := make(chan struct{})
	releaseCh := make(chan struct{})
	rt.mu.Lock()
	rt.onStreamUpload = func(_ context.Context, req sandbox.UploadStreamRequest) (daemonv1.UploadState, int, error, bool) {
		close(startedCh)
		<-releaseCh
		return daemonv1.UploadState{}, 0, sandbox.ErrRuntimeDaemonUnreachable, true
	}
	rt.mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _, _ = svc.Upload(ctx, sandbox.UploadParams{
			CallerID: "caller-a", SandboxID: sb.ID, UploadKey: "up-live",
			Mode: daemonv1.UploadModeFile, Target: "/work/workspace/live.txt",
			ContentSHA256: sha, ContentType: daemonv1.ContentTypeOctetStream, Body: strings.NewReader("live"),
		})
	}()
	<-startedCh

	// While normal starting is active:
	// - sandboxes.writeFenced MUST be false
	// - same key POST -> ErrUploadInProgress
	// - different key POST -> ErrBusy
	// - POST exports -> ErrBusy
	sbLive, _ := svc.Get(ctx, "caller-a", sb.ID)
	if sbLive.WriteFenced {
		t.Fatal("normal active starting upload must not set writeFenced")
	}
	if _, _, err := svc.Upload(ctx, sandbox.UploadParams{
		CallerID: "caller-a", SandboxID: sb.ID, UploadKey: "up-live",
		Mode: daemonv1.UploadModeFile, Target: "/work/workspace/live.txt",
		ContentSHA256: sha, ContentType: daemonv1.ContentTypeOctetStream, Body: strings.NewReader("live"),
	}); !errors.Is(err, sandbox.ErrUploadInProgress) {
		t.Fatalf("expected ErrUploadInProgress for same key, got %v", err)
	}
	if _, _, err := svc.Upload(ctx, sandbox.UploadParams{
		CallerID: "caller-a", SandboxID: sb.ID, UploadKey: "up-other",
		Mode: daemonv1.UploadModeFile, Target: "/work/workspace/other.txt",
		ContentSHA256: sha, ContentType: daemonv1.ContentTypeOctetStream, Body: strings.NewReader("other"),
	}); !errors.Is(err, sandbox.ErrBusy) {
		t.Fatalf("expected ErrBusy for different key during active starting, got %v", err)
	}
	if _, err := svc.Export(ctx, sandbox.ExportParams{
		CallerID: "caller-a", SandboxID: sb.ID,
		Request: daemonv1.ExportRequest{Paths: []string{"workspace"}, Format: daemonv1.ExportFormatTarGzip},
	}); !errors.Is(err, sandbox.ErrBusy) {
		t.Fatalf("expected ErrBusy for export during active starting, got %v", err)
	}

	// Simulate CP hard kill + restart while starting is in DB (create a fresh Service on same store
	// and call RecoverOnStartup before releasing the old goroutine).
	svc2, err := sandbox.New(store, rt, sandbox.Options{
		GlobalMaxActive: 4,
		GlobalMaxQueued: 4,
		Callers:         []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 2, MaxQueued: 2}},
		Templates:       []sandbox.TemplateSpec{defaultTemplate()},
		Now:             clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := svc2.RecoverOnStartup(ctx)
	if err != nil || recovered != 1 {
		t.Fatalf("expected 1 recovered starting upload on restart, got %d err=%v", recovered, err)
	}
	close(releaseCh)
	wg.Wait()

	// After restart: first new write and export MUST see ErrWriteFenced (NOT ErrBusy),
	// and DELETE MUST still succeed (202) and finalize without leaving starting!
	if _, _, err := svc2.Upload(ctx, sandbox.UploadParams{
		CallerID: "caller-a", SandboxID: sb.ID, UploadKey: "up-after-restart",
		Mode: daemonv1.UploadModeFile, Target: "/work/workspace/new.txt",
		ContentSHA256: sha, ContentType: daemonv1.ContentTypeOctetStream, Body: strings.NewReader("x"),
	}); !errors.Is(err, sandbox.ErrWriteFenced) {
		t.Fatalf("expected ErrWriteFenced after CP restart, got %v", err)
	}
	if _, err := svc2.Export(ctx, sandbox.ExportParams{
		CallerID: "caller-a", SandboxID: sb.ID,
		Request: daemonv1.ExportRequest{Paths: []string{"workspace"}, Format: daemonv1.ExportFormatTarGzip},
	}); !errors.Is(err, sandbox.ErrWriteFenced) {
		t.Fatalf("expected ErrWriteFenced for export after CP restart, got %v", err)
	}

	delView, delStatus, err := svc2.Delete(ctx, "caller-a", sb.ID)
	if err != nil || delStatus != http.StatusAccepted || delView.State != sandbox.StateTerminating {
		t.Fatalf("DELETE must not be blocked by writeFenced: status=%d view=%+v err=%v", delStatus, delView, err)
	}
	for range 4 {
		svc2.Step(ctx)
		svc2.WaitIdle()
	}
	finalRec, err := svc2.GetUploadByKey(ctx, "caller-a", sb.ID, "up-live")
	if err != nil || finalRec.Status != sandbox.UploadStatusUnknown || finalRec.ContentAvailable {
		t.Fatalf("expected terminated upload receipt status=unknown contentAvailable=false, got %+v err=%v", finalRec, err)
	}
	if _, err := svc2.Export(ctx, sandbox.ExportParams{
		CallerID: "caller-a", SandboxID: sb.ID,
		Request: daemonv1.ExportRequest{Paths: []string{"workspace"}, Format: daemonv1.ExportFormatTarGzip},
	}); !errors.Is(err, sandbox.ErrContentUnavailable) {
		t.Fatalf("expected ErrContentUnavailable for export on terminated sandbox, got %v", err)
	}
}

func TestPodLossClosesStartingUploadToUnknown(t *testing.T) {
	ctx := context.Background()
	store, _ := sqlitetest.New(t)
	clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	rt := newFakeRuntime(clock)

	svc, err := sandbox.New(store, rt, sandbox.Options{
		GlobalMaxActive: 4,
		GlobalMaxQueued: 4,
		Callers:         []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 2, MaxQueued: 2}},
		Templates:       []sandbox.TemplateSpec{defaultTemplate()},
		Now:             clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	sb := createReadySandbox(t, svc, "caller-a", "ck-podloss")
	sha := strings.Repeat("d", 64)
	fp, _ := sandbox.ComputeUploadFingerprint(sha, daemonv1.UploadModeFile, "/work/workspace/x.txt")
	if _, err := store.BeginSandboxUpload(ctx, sandbox.BeginUploadParams{
		CallerID: "caller-a", SandboxID: sb.ID, UploadKey: "up-lost", AttemptID: "att-lost", RequestFingerprint: fp,
		Mode: daemonv1.UploadModeFile, Target: "/work/workspace/x.txt", ContentSHA256: sha,
		UploadTimeout: 2 * time.Minute, Now: clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate Pod disappearing from cluster.
	rt.mu.Lock()
	delete(rt.pods, sb.ID)
	rt.mu.Unlock()

	svc.Step(ctx)
	svc.WaitIdle()
	svc.Step(ctx)
	svc.WaitIdle()

	got, err := svc.GetUploadByKey(ctx, "caller-a", sb.ID, "up-lost")
	if err != nil || got.Status != sandbox.UploadStatusUnknown || got.ContentAvailable {
		t.Fatalf("expected starting upload closed to unknown after Pod loss, got %+v err=%v", got, err)
	}
}

// Keep unused io import guard clean.
var _ io.Reader

func TestPreDialErrorDoesNotFenceAndUnrecognizedFailureCodeStaysUnknown(t *testing.T) {
	ctx := context.Background()
	store, _ := sqlitetest.New(t)
	clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	rt := newFakeRuntime(clock)

	svc, err := sandbox.New(store, rt, sandbox.Options{
		GlobalMaxActive: 4,
		GlobalMaxQueued: 4,
		Callers:         []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 2, MaxQueued: 2}},
		Templates:       []sandbox.TemplateSpec{defaultTemplate()},
		Now:             clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	sb := createReadySandbox(t, svc, "caller-a", "ck-predial")
	sha := strings.Repeat("e", 64)

	// 1. Pre-dial K8s GET error: guaranteed zero dispatch -> returns ErrUnavailable,
	//    does NOT fence sandbox and does NOT swallow the uploadKey!
	rt.mu.Lock()
	rt.onStreamUpload = func(_ context.Context, _ sandbox.UploadStreamRequest) (daemonv1.UploadState, int, error, bool) {
		return daemonv1.UploadState{}, 0, sandbox.WrapPreDialError(errors.New("k8s apiserver transient error")), true
	}
	rt.mu.Unlock()
	if _, _, err := svc.Upload(ctx, sandbox.UploadParams{
		CallerID: "caller-a", SandboxID: sb.ID, UploadKey: "up-reuse-after-predial",
		Mode: daemonv1.UploadModeFile, Target: "/work/workspace/p.txt",
		ContentSHA256: sha, ContentType: daemonv1.ContentTypeOctetStream, Body: strings.NewReader("abc"),
	}); !errors.Is(err, sandbox.ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable on pre-dial K8s error, got %v", err)
	}
	sbAfter, _ := svc.Get(ctx, "caller-a", sb.ID)
	if sbAfter.WriteFenced {
		t.Fatal("pre-dial K8s error must NOT set writeFenced")
	}
	if _, err := svc.GetUploadByKey(ctx, "caller-a", sb.ID, "up-reuse-after-predial"); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("pre-dial K8s error must NOT retain uploadKey, got err=%v", err)
	}

	// Same key can now be reused and succeed!
	committedAt := daemonv1.FormatTimestamp(clock.Now())
	rt.mu.Lock()
	rt.onStreamUpload = func(_ context.Context, _ sandbox.UploadStreamRequest) (daemonv1.UploadState, int, error, bool) {
		return daemonv1.UploadState{
			UploadKey: "up-reuse-after-predial", Mode: daemonv1.UploadModeFile, Target: "/work/workspace/p.txt",
			ContentSHA256: sha, Status: daemonv1.UploadStatusCommitted, Source: daemonv1.SourceSandbox,
			CompressedBytes: 3, UncompressedBytes: 3, EntryCount: 1, CommittedAt: &committedAt,
		}, http.StatusCreated, nil, true
	}
	rt.mu.Unlock()
	rec, created, err := svc.Upload(ctx, sandbox.UploadParams{
		CallerID: "caller-a", SandboxID: sb.ID, UploadKey: "up-reuse-after-predial",
		Mode: daemonv1.UploadModeFile, Target: "/work/workspace/p.txt",
		ContentSHA256: sha, ContentType: daemonv1.ContentTypeOctetStream, Body: strings.NewReader("abc"),
	})
	if err != nil || !created || rec.Status != sandbox.UploadStatusCommitted {
		t.Fatalf("expected reused key after pre-dial rollback to succeed, got rec=%+v created=%v err=%v", rec, created, err)
	}

	// 2. Unrecognized daemon failed errorCode during background reconciliation MUST NOT
	//    default to SANDBOX_ARCHIVE_INVALID; upload stays unknown + writeFenced!
	unknownCode := "MYSTERY_UNRECOGNIZED_ERROR"
	rt.mu.Lock()
	rt.onStreamUpload = func(_ context.Context, _ sandbox.UploadStreamRequest) (daemonv1.UploadState, int, error, bool) {
		return daemonv1.UploadState{}, 0, sandbox.ErrRuntimeDaemonUnreachable, true
	}
	rt.onGetUpload = func(_ context.Context, _, _, _ string, _ bool) (daemonv1.UploadState, error, bool) {
		return daemonv1.UploadState{
			UploadKey: "up-weird-err", Mode: daemonv1.UploadModeFile, Target: "/work/workspace/w.txt",
			ContentSHA256: sha, Status: daemonv1.UploadStatusFailed, Source: daemonv1.SourceSandbox,
			ErrorCode: &unknownCode,
		}, nil, true
	}
	rt.mu.Unlock()
	if _, _, err := svc.Upload(ctx, sandbox.UploadParams{
		CallerID: "caller-a", SandboxID: sb.ID, UploadKey: "up-weird-err",
		Mode: daemonv1.UploadModeFile, Target: "/work/workspace/w.txt",
		ContentSHA256: sha, ContentType: daemonv1.ContentTypeOctetStream, Body: strings.NewReader("abc"),
	}); !errors.Is(err, sandbox.ErrOperationUnknown) {
		t.Fatalf("expected ErrOperationUnknown, got %v", err)
	}
	svc.Step(ctx)
	svc.WaitIdle()
	gotWeird, err := svc.GetUploadByKey(ctx, "caller-a", sb.ID, "up-weird-err")
	if err != nil || gotWeird.Status != sandbox.UploadStatusUnknown {
		t.Fatalf("unrecognized daemon failure code must NOT be defaulted to failed/ARCHIVE_INVALID, got %+v err=%v", gotWeird, err)
	}
}

func TestExpiredUploadNeverUnfencesOnLateCommittedAndStaleAttemptCannotTerminate(t *testing.T) {
	ctx := context.Background()
	store, _ := sqlitetest.New(t)
	clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	rt := newFakeRuntime(clock)

	svc, err := sandbox.New(store, rt, sandbox.Options{
		GlobalMaxActive: 4,
		GlobalMaxQueued: 4,
		Callers:         []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 2, MaxQueued: 2}},
		Templates:       []sandbox.TemplateSpec{defaultTemplate()},
		Now:             clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	sb := createReadySandbox(t, svc, "caller-a", "ck-exp-cas")
	sha := strings.Repeat("f", 64)

	// 1. Upload fails transport -> unknown + writeFenced.
	rt.mu.Lock()
	rt.onStreamUpload = func(_ context.Context, _ sandbox.UploadStreamRequest) (daemonv1.UploadState, int, error, bool) {
		return daemonv1.UploadState{}, 0, sandbox.ErrRuntimeDaemonUnreachable, true
	}
	rt.mu.Unlock()
	if _, _, err := svc.Upload(ctx, sandbox.UploadParams{
		CallerID: "caller-a", SandboxID: sb.ID, UploadKey: "up-late-commit",
		Mode: daemonv1.UploadModeFile, Target: "/work/workspace/late.txt",
		ContentSHA256: sha, ContentType: daemonv1.ContentTypeOctetStream, Body: strings.NewReader("abc"),
	}); !errors.Is(err, sandbox.ErrOperationUnknown) {
		t.Fatalf("expected ErrOperationUnknown, got %v", err)
	}

	// 2. Stale attemptID calling ExpirePendingUploadAndTerminate MUST NOT terminate ready sandbox!
	if applied, err := store.ExpirePendingUploadAndTerminate(ctx, sb.ID, "up-late-commit", "stale-attempt-id", sandbox.ReasonWriteFenceTimeout, clock.Now().Add(200*time.Second)); err != nil || applied {
		t.Fatalf("stale attemptID must not terminate ready sandbox: applied=%v err=%v", applied, err)
	}
	if cur, _ := svc.Get(ctx, "caller-a", sb.ID); cur.State != sandbox.StateReady {
		t.Fatalf("ready sandbox was terminated by stale attemptID: %+v", cur)
	}

	// 3. Advance clock PAST uploadDeadlineAt+30s (120s+30s=150s), while daemon now returns committed!
	//    Reconciler MUST transition ready -> terminating (write_fence_timeout) and NEVER clearFence/reopen;
	//    then pre-delete bounded probe saves the genuine committed receipt without reopening!
	committedAt := daemonv1.FormatTimestamp(clock.Now().Add(10 * time.Second))
	rt.mu.Lock()
	rt.onGetUpload = func(_ context.Context, _, _, _ string, _ bool) (daemonv1.UploadState, error, bool) {
		return daemonv1.UploadState{
			UploadKey: "up-late-commit", Mode: daemonv1.UploadModeFile, Target: "/work/workspace/late.txt",
			ContentSHA256: sha, Status: daemonv1.UploadStatusCommitted, Source: daemonv1.SourceSandbox,
			CompressedBytes: 3, UncompressedBytes: 3, EntryCount: 1, CommittedAt: &committedAt,
		}, nil, true
	}
	rt.mu.Unlock()

	clock.Advance(150 * time.Second)
	svc.Step(ctx)
	svc.WaitIdle()

	sbAfterExp, _ := svc.Get(ctx, "caller-a", sb.ID)
	if sbAfterExp.State != sandbox.StateTerminating || !sbAfterExp.WriteFenced || sbAfterExp.TerminationReason == nil || *sbAfterExp.TerminationReason != sandbox.ReasonWriteFenceTimeout {
		t.Fatalf("expected expired upload to transition ready->terminating(write_fence_timeout) without unfencing, got %+v", sbAfterExp)
	}

	// Next Step runs reconcileTerminating (pre-delete bounded probe -> saves committed -> deletes Pod/Secret -> terminated).
	for range 3 {
		svc.Step(ctx)
		svc.WaitIdle()
	}
	sbTerm, _ := svc.Get(ctx, "caller-a", sb.ID)
	recTerm, err := svc.GetUploadByKey(ctx, "caller-a", sb.ID, "up-late-commit")
	if err != nil || sbTerm.State != sandbox.StateTerminated || recTerm.Status != sandbox.UploadStatusCommitted || recTerm.ContentAvailable {
		t.Fatalf("expected terminated sandbox preserving factual committed receipt with contentAvailable=false, sb=%+v rec=%+v err=%v", sbTerm, recTerm, err)
	}
}

func TestUploadDaemonLifecycleErrorsPersistFailedAndHandleProbeInterleaving(t *testing.T) {
	ctx := context.Background()
	sha := strings.Repeat("d", 64)
	newHarness := func(t *testing.T) (*sandbox.Service, sandbox.Store, *fakeRuntime, *fakeClock) {
		t.Helper()
		store, _ := sqlitetest.New(t)
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		rt := newFakeRuntime(clock)
		svc, err := sandbox.New(store, rt, sandbox.Options{
			GlobalMaxActive: 4,
			GlobalMaxQueued: 4,
			Callers:         []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 2, MaxQueued: 2}},
			Templates:       []sandbox.TemplateSpec{defaultTemplate()},
			Now:             clock.Now,
		})
		if err != nil {
			t.Fatal(err)
		}
		return svc, store, rt, clock
	}

	// 1. STOPPING / DEADLINE_EXPIRED / IDLE_FENCED / DAEMON_UNHEALTHY MUST NOT delete
	//    the SQLite row via RollbackStartingUpload; each persists deterministic failed
	//    (SANDBOX_INVALID_STATE) and returns ErrInvalidState (409).
	for _, daemonCode := range []string{
		daemonv1.ErrCodeStopping,
		daemonv1.ErrCodeDeadlineExpired,
		daemonv1.ErrCodeIdleFenced,
		daemonv1.ErrCodeDaemonUnhealthy,
	} {
		t.Run("deterministic_"+daemonCode, func(t *testing.T) {
			svc, _, rt, _ := newHarness(t)
			sb := createReadySandbox(t, svc, "caller-a", "ck-"+daemonCode)
			rt.mu.Lock()
			rt.onStreamUpload = func(_ context.Context, _ sandbox.UploadStreamRequest) (daemonv1.UploadState, int, error, bool) {
				return daemonv1.UploadState{}, http.StatusConflict, &sandbox.DaemonAPIError{
					StatusCode: http.StatusConflict,
					Body:       daemonv1.ErrorResponse{Code: daemonCode, Message: "lifecycle refused"},
				}, true
			}
			rt.mu.Unlock()

			key := "up-" + daemonCode
			_, _, err := svc.Upload(ctx, sandbox.UploadParams{
				CallerID: "caller-a", SandboxID: sb.ID, UploadKey: key,
				Mode: daemonv1.UploadModeFile, Target: "/work/workspace/f.txt",
				ContentSHA256: sha, ContentType: daemonv1.ContentTypeOctetStream,
				Body: strings.NewReader("abc"),
			})
			if !errors.Is(err, sandbox.ErrInvalidState) {
				t.Fatalf("daemon %s expected ErrInvalidState (409), got %v", daemonCode, err)
			}
			// Row MUST be retained as failed SANDBOX_INVALID_STATE (NOT rolled back/deleted).
			rec, getErr := svc.GetUploadByKey(ctx, "caller-a", sb.ID, key)
			if getErr != nil || rec.Status != sandbox.UploadStatusFailed || rec.ErrorCode == nil || *rec.ErrorCode != "SANDBOX_INVALID_STATE" {
				t.Fatalf("daemon %s expected persisted failed SANDBOX_INVALID_STATE, got rec=%+v err=%v", daemonCode, rec, getErr)
			}
			// Retrying same key MUST return ErrUploadKeyFailed (key is consumed).
			_, _, retryErr := svc.Upload(ctx, sandbox.UploadParams{
				CallerID: "caller-a", SandboxID: sb.ID, UploadKey: key,
				Mode: daemonv1.UploadModeFile, Target: "/work/workspace/f.txt",
				ContentSHA256: sha, ContentType: daemonv1.ContentTypeOctetStream,
				Body: strings.NewReader("abc"),
			})
			if !errors.Is(retryErr, sandbox.ErrUploadKeyFailed) {
				t.Fatalf("retry of failed key after %s expected ErrUploadKeyFailed, got %v", daemonCode, retryErr)
			}
		})
	}

	// 2. BUSY MUST keep rollback behavior so the caller can reuse the exact same key.
	t.Run("busy_keeps_rollback", func(t *testing.T) {
		svc, _, rt, clock := newHarness(t)
		sb := createReadySandbox(t, svc, "caller-a", "ck-busy-keep")
		var calls int
		rt.mu.Lock()
		rt.onStreamUpload = func(_ context.Context, req sandbox.UploadStreamRequest) (daemonv1.UploadState, int, error, bool) {
			calls++
			if calls == 1 {
				return daemonv1.UploadState{}, http.StatusConflict, &sandbox.DaemonAPIError{
					StatusCode: http.StatusConflict,
					Body:       daemonv1.ErrorResponse{Code: daemonv1.ErrCodeBusy, Message: "busy"},
				}, true
			}
			committedAt := daemonv1.FormatTimestamp(clock.Now())
			return daemonv1.UploadState{
				UploadKey: req.UploadKey, Mode: req.Mode, Target: req.Target,
				ContentSHA256: req.ContentSHA256, Status: daemonv1.UploadStatusCommitted,
				Source: daemonv1.SourceSandbox, CompressedBytes: 3, UncompressedBytes: 3,
				EntryCount: 1, CommittedAt: &committedAt,
			}, http.StatusCreated, nil, true
		}
		rt.mu.Unlock()

		_, _, err := svc.Upload(ctx, sandbox.UploadParams{
			CallerID: "caller-a", SandboxID: sb.ID, UploadKey: "up-busy-reuse",
			Mode: daemonv1.UploadModeFile, Target: "/work/workspace/b.txt",
			ContentSHA256: sha, ContentType: daemonv1.ContentTypeOctetStream,
			Body: strings.NewReader("abc"),
		})
		if !errors.Is(err, sandbox.ErrBusy) {
			t.Fatalf("expected ErrBusy, got %v", err)
		}
		if _, gErr := svc.GetUploadByKey(ctx, "caller-a", sb.ID, "up-busy-reuse"); !errors.Is(gErr, sandbox.ErrNotFound) {
			t.Fatalf("expected BUSY placeholder rolled back (404), got %v", gErr)
		}
		rec, created, err := svc.Upload(ctx, sandbox.UploadParams{
			CallerID: "caller-a", SandboxID: sb.ID, UploadKey: "up-busy-reuse",
			Mode: daemonv1.UploadModeFile, Target: "/work/workspace/b.txt",
			ContentSHA256: sha, ContentType: daemonv1.ContentTypeOctetStream,
			Body: strings.NewReader("abc"),
		})
		if err != nil || !created || rec.Status != sandbox.UploadStatusCommitted {
			t.Fatalf("expected reused key after BUSY rollback to succeed, got rec=%+v created=%v err=%v", rec, created, err)
		}
	})

	// 3. Interleaving A: terminating probe already wrote failed (UPLOAD_NOT_RECEIVED) for
	//    this attempt BEFORE StreamUpload returns 409 STOPPING -> MUST return ErrInvalidState
	//    (NOT 503 ErrOperationUnknown) and MUST NOT overwrite the finalized errorCode.
	t.Run("interleaved_probe_wrote_failed_first", func(t *testing.T) {
		svc, store, rt, clock := newHarness(t)
		sb := createReadySandbox(t, svc, "caller-a", "ck-interleave-failed")
		rt.mu.Lock()
		rt.onStreamUpload = func(_ context.Context, req sandbox.UploadStreamRequest) (daemonv1.UploadState, int, error, bool) {
			pending, ok, err := store.GetPendingSandboxUpload(ctx, req.SandboxID)
			if err != nil || !ok {
				t.Fatalf("expected pending upload row during StreamUpload: ok=%v err=%v", ok, err)
			}
			applied, err := store.CompleteUploadFailed(ctx, req.SandboxID, req.UploadKey, pending.AttemptID, "", sandbox.UploadErrorNotReceived, false, clock.Now())
			if err != nil || !applied {
				t.Fatalf("probe CompleteUploadFailed failed: applied=%v err=%v", applied, err)
			}
			return daemonv1.UploadState{}, http.StatusConflict, &sandbox.DaemonAPIError{
				StatusCode: http.StatusConflict,
				Body:       daemonv1.ErrorResponse{Code: daemonv1.ErrCodeStopping, Message: "stopping"},
			}, true
		}
		rt.mu.Unlock()

		_, _, err := svc.Upload(ctx, sandbox.UploadParams{
			CallerID: "caller-a", SandboxID: sb.ID, UploadKey: "up-interleave-failed",
			Mode: daemonv1.UploadModeFile, Target: "/work/workspace/if.txt",
			ContentSHA256: sha, ContentType: daemonv1.ContentTypeOctetStream,
			Body: strings.NewReader("abc"),
		})
		if !errors.Is(err, sandbox.ErrInvalidState) {
			t.Fatalf("expected ErrInvalidState (409) without false 503 when probe already wrote failed, got %v", err)
		}
		rec, getErr := svc.GetUploadByKey(ctx, "caller-a", sb.ID, "up-interleave-failed")
		if getErr != nil || rec.Status != sandbox.UploadStatusFailed || rec.ErrorCode == nil || *rec.ErrorCode != sandbox.UploadErrorNotReceived {
			t.Fatalf("finalized failed row must remain untouched (UPLOAD_NOT_RECEIVED), got rec=%+v err=%v", rec, getErr)
		}
	})

	// 4. Interleaving B: FinalizeSandboxTerminated already finalized sandbox -> terminated and
	//    froze starting -> unknown BEFORE StreamUpload returns 409 STOPPING -> MUST return
	//    ErrInvalidState (NOT 503) and MUST NOT mutate the finalized terminal unknown row.
	t.Run("interleaved_terminated_unknown_first", func(t *testing.T) {
		svc, store, rt, clock := newHarness(t)
		sb := createReadySandbox(t, svc, "caller-a", "ck-interleave-term")
		rt.mu.Lock()
		rt.onStreamUpload = func(_ context.Context, req sandbox.UploadStreamRequest) (daemonv1.UploadState, int, error, bool) {
			if _, _, err := svc.Delete(ctx, "caller-a", req.SandboxID); err != nil {
				t.Fatalf("Delete during upload failed: %v", err)
			}
			if err := store.MarkSandboxPodCleaned(ctx, req.SandboxID, clock.Now()); err != nil {
				t.Fatalf("MarkSandboxPodCleaned failed: %v", err)
			}
			if err := store.MarkSandboxSecretCleaned(ctx, req.SandboxID, clock.Now()); err != nil {
				t.Fatalf("MarkSandboxSecretCleaned failed: %v", err)
			}
			if applied, err := store.FinalizeSandboxTerminated(ctx, req.SandboxID, clock.Now()); err != nil || !applied {
				t.Fatalf("FinalizeSandboxTerminated failed: applied=%v err=%v", applied, err)
			}
			return daemonv1.UploadState{}, http.StatusConflict, &sandbox.DaemonAPIError{
				StatusCode: http.StatusConflict,
				Body:       daemonv1.ErrorResponse{Code: daemonv1.ErrCodeStopping, Message: "stopping"},
			}, true
		}
		rt.mu.Unlock()

		_, _, err := svc.Upload(ctx, sandbox.UploadParams{
			CallerID: "caller-a", SandboxID: sb.ID, UploadKey: "up-interleave-term",
			Mode: daemonv1.UploadModeFile, Target: "/work/workspace/it.txt",
			ContentSHA256: sha, ContentType: daemonv1.ContentTypeOctetStream,
			Body: strings.NewReader("abc"),
		})
		if !errors.Is(err, sandbox.ErrInvalidState) {
			t.Fatalf("expected ErrInvalidState (409) without false 503 when sandbox already terminated, got %v", err)
		}
		rec, getErr := svc.GetUploadByKey(ctx, "caller-a", sb.ID, "up-interleave-term")
		if getErr != nil || rec.Status != sandbox.UploadStatusUnknown || rec.ContentAvailable {
			t.Fatalf("finalized terminal unknown row must remain untouched, got rec=%+v err=%v", rec, getErr)
		}
	})
}
