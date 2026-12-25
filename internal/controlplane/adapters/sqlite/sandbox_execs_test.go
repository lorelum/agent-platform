package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

func TestSandboxExecsMigrationV55ToV56AndInvariants(t *testing.T) {
	ctx := context.Background()
	srcPath := filepath.Join(t.TempDir(), "v55.db")
	rawDB, err := sql.Open("sqlite", srcPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	migrations, err := migrationProvider(rawDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.UpTo(ctx, 55); err != nil {
		t.Fatal(err)
	}

	const sbID = "11111111-1111-4111-8111-111111111111"
	nowStr := "2026-12-24T12:00:00Z"
	deadlineStr := "2026-12-24T12:30:00Z"
	if _, err := rawDB.Exec(`INSERT INTO sandboxes (
		id, caller_id, create_key, request_fingerprint, creation_id,
		request_defaults_json, template_name, network, resource_profile,
		template_snapshot_json, template_env_json, labels_json,
		queue_timeout_seconds, provisioning_timeout_seconds, idle_timeout_seconds, ttl_seconds,
		state, write_fenced, created_at, queue_deadline_at, dequeued_at, provisioning_deadline_at,
		ready_at, deadline_at, secret_name, secret_uid, secret_op, secret_cleaned,
		pod_name, pod_uid, pod_op, pod_cleaned, updated_at
	) VALUES (
		?, 'caller-a', 'ck-v55',
		'sha256:1111111111111111111111111111111111111111111111111111111111111111', 'cid-1',
		'{"resourceProfile":"standard","network":"none","queueTimeoutSeconds":300,"provisioningTimeoutSeconds":120,"idleTimeoutSeconds":300,"ttlSeconds":1800}',
		'ubuntu-node-offline', 'none', 'standard',
		'{"name":"ubuntu-node-offline","platform":"linux/amd64","imageDigest":"img","daemonImageDigest":"dimg","uid":1000,"gid":1000,"defaultWorkdir":"/work/workspace","cpuMillis":2000,"memoryMiB":4096,"ephemeralStorageMiB":4096,"workVolumeMiB":4096}',
		'{"TPL_FLAG":"from-v55"}', '{}', 300, 120, 300, 1800,
		'ready', 0, ?, ?, ?, ?, ?, ?,
		'sbx-11111111-1111-4111-8111-111111111111-tls', 'sec-uid-1', 'succeeded', 0,
		'sbx-11111111-1111-4111-8111-111111111111', 'pod-uid-1', 'succeeded', 0, ?
	)`, sbID, nowStr, "2026-12-24T12:05:00Z", nowStr, "2026-12-24T12:02:00Z", nowStr, deadlineStr, nowStr); err != nil {
		t.Fatalf("seed v55 sandbox: %v", err)
	}
	if _, err := rawDB.Exec(`INSERT INTO sandbox_uploads (
		sandbox_id, caller_id, upload_key, attempt_id, request_fingerprint,
		mode, target, content_sha256, status, source,
		compressed_bytes, uncompressed_bytes, entry_count,
		upload_deadline_at, committed_at, created_at, updated_at
	) VALUES (
		?, 'caller-a', 'up-v55', 'att-v55',
		'sha256:2222222222222222222222222222222222222222222222222222222222222222',
		'directory', '/work/workspace', '4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a',
		'committed', 'sandbox', 128, 256, 2, ?, ?, ?, ?
	)`, sbID, deadlineStr, nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("seed v55 upload: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	// Copy v55 DB and upgrade via production Open() path.
	copyPath := filepath.Join(t.TempDir(), "upgraded-v56.db")
	rawBytes, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copyPath, rawBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, copyPath)
	if err != nil {
		t.Fatalf("production Open() v55->v56 failed: %v", err)
	}
	defer store.Close()

	// Existing sandbox & upload history preserved.
	sb, err := store.GetSandbox(ctx, "caller-a", sbID)
	if err != nil || sb.State != sandbox.StateReady || sb.PodUID != "pod-uid-1" || sb.TemplateEnv["TPL_FLAG"] != "from-v55" {
		t.Fatalf("v55 sandbox altered during upgrade: %+v err=%v", sb, err)
	}
	up, _, err := store.GetSandboxUpload(ctx, "caller-a", sbID, "up-v55")
	if err != nil || up.Status != sandbox.UploadStatusCommitted {
		t.Fatalf("v55 upload altered during upgrade: %+v err=%v", up, err)
	}

	now := time.Date(2026, 12, 24, 12, 1, 0, 0, time.UTC)
	secretArgv := "SECRET_ARGV_SENTINEL_DO_NOT_STORE"
	secretEnvVal := "SECRET_ENV_SENTINEL_DO_NOT_STORE"

	// 1. Reserve unconfirmed starting exec (omitted cwd defaults to templateSnapshot.defaultWorkdir).
	const exec1 = "33333333-3333-4333-8333-333333333331"
	b1, err := store.BeginSandboxExec(ctx, sandbox.BeginExecParams{
		CallerID:       "caller-a",
		SandboxID:      sbID,
		OpKey:          "op-1",
		ExecID:         exec1,
		Argv:           []string{"echo", secretArgv},
		Env:            map[string]string{"MY_SECRET": secretEnvVal},
		StdinSHA256:    daemonv1.EmptyBytesSHA256,
		TimeoutSeconds: 300,
		InjectGateway:  false,
		Now:            now,
	})
	if err != nil || b1.Replay || b1.Exec.Status != sandbox.ExecStatusStarting || b1.Exec.Cwd != "/work/workspace" {
		t.Fatalf("BeginSandboxExec failed: %+v err=%v", b1, err)
	}

	// 2. Cross-placeholder mutex: BeginUpload and second BeginExec both see ErrBusy while exec1 is unconfirmed starting.
	sha1 := "4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a"
	upFP, _ := sandbox.ComputeUploadFingerprint(sha1, daemonv1.UploadModeFile, "/work/workspace/f.txt")
	if _, err := store.BeginSandboxUpload(ctx, sandbox.BeginUploadParams{
		CallerID: "caller-a", SandboxID: sbID, UploadKey: "up-cross", AttemptID: "att-cross",
		RequestFingerprint: upFP, Mode: daemonv1.UploadModeFile, Target: "/work/workspace/f.txt",
		ContentSHA256: sha1, UploadTimeout: time.Minute, Now: now,
	}); !errors.Is(err, sandbox.ErrBusy) {
		t.Fatalf("expected ErrBusy for upload during unconfirmed exec, got %v", err)
	}
	if _, err := store.BeginSandboxExec(ctx, sandbox.BeginExecParams{
		CallerID: "caller-a", SandboxID: sbID, OpKey: "op-2", ExecID: "33333333-3333-4333-8333-333333333332",
		Argv: []string{"true"}, StdinSHA256: daemonv1.EmptyBytesSHA256, TimeoutSeconds: 60, Now: now,
	}); !errors.Is(err, sandbox.ErrBusy) {
		t.Fatalf("expected ErrBusy for second exec during unconfirmed exec, got %v", err)
	}

	// 3. Same key replay succeeds even while starting; different param (e.g. injectGateway=true) -> ErrIdempotencyConflict.
	rep, err := store.BeginSandboxExec(ctx, sandbox.BeginExecParams{
		CallerID: "caller-a", SandboxID: sbID, OpKey: "op-1", ExecID: "33333333-3333-4333-8333-333333333399",
		Argv: []string{"echo", secretArgv}, Env: map[string]string{"MY_SECRET": secretEnvVal},
		StdinSHA256: daemonv1.EmptyBytesSHA256, TimeoutSeconds: 300, InjectGateway: false, Now: now,
	})
	if err != nil || !rep.Replay || rep.Exec.ExecID != exec1 {
		t.Fatalf("expected replay of exec1, got %+v err=%v", rep, err)
	}
	if _, err := store.BeginSandboxExec(ctx, sandbox.BeginExecParams{
		CallerID: "caller-a", SandboxID: sbID, OpKey: "op-1", ExecID: "33333333-3333-4333-8333-333333333398",
		Argv: []string{"echo", secretArgv}, Env: map[string]string{"MY_SECRET": secretEnvVal},
		StdinSHA256: daemonv1.EmptyBytesSHA256, TimeoutSeconds: 300, InjectGateway: true, Now: now,
	}); !errors.Is(err, sandbox.ErrIdempotencyConflict) {
		t.Fatalf("expected ErrIdempotencyConflict on injectGateway toggle, got %v", err)
	}

	// 4. Triple identity mismatch rejected (never updates or clears fence);
	// monotonic state & counter updates: fast-exit succeeded cannot be overwritten by late running 202.
	exitZero := 0
	cleanTrue := true
	startedStr := sandbox.FormatTimestamp(now)
	finishedStr := sandbox.FormatTimestamp(now.Add(2 * time.Second))
	if _, _, err := store.ApplyObservedExecState(ctx, sbID, exec1, daemonv1.ExecState{
		ExecID: exec1, OpKey: "wrong-op-key", RequestFingerprint: b1.Exec.RequestFingerprint,
		Status: daemonv1.ExecStatusSucceeded, Source: daemonv1.SourceSandbox,
		ExitCode: &exitZero, ReapClean: &cleanTrue, StartedAt: &startedStr, FinishedAt: &finishedStr,
	}, true, now.Add(time.Second)); !errors.Is(err, sandbox.ErrRuntimeIdentityInvalid) {
		t.Fatalf("expected ErrRuntimeIdentityInvalid on wrong opKey, got %v", err)
	}
	stDone := daemonv1.ExecState{
		ExecID: exec1, OpKey: "op-1", RequestFingerprint: b1.Exec.RequestFingerprint,
		Status: daemonv1.ExecStatusSucceeded, Source: daemonv1.SourceSandbox,
		ExitCode: &exitZero, StdoutBytes: 500, StdoutRetainedBytes: 500,
		ReapClean: &cleanTrue, StartedAt: &startedStr, FinishedAt: &finishedStr,
	}
	gotDone, applied, err := store.ApplyObservedExecState(ctx, sbID, exec1, stDone, false, now.Add(2*time.Second))
	if err != nil || !applied || gotDone.Status != sandbox.ExecStatusSucceeded || !gotDone.DispatchConfirmed {
		t.Fatalf("ApplyObservedExecState succeeded failed: %+v applied=%v err=%v", gotDone, applied, err)
	}
	stLateRun := daemonv1.ExecState{
		ExecID: exec1, OpKey: "op-1", RequestFingerprint: b1.Exec.RequestFingerprint,
		Status: daemonv1.ExecStatusRunning, Source: daemonv1.SourceSandbox,
		StdoutBytes: 10, StdoutRetainedBytes: 10, StartedAt: &startedStr,
	}
	gotAfterLate, appliedLate, err := store.ApplyObservedExecState(ctx, sbID, exec1, stLateRun, false, now.Add(3*time.Second))
	if err != nil || appliedLate || gotAfterLate.Status != sandbox.ExecStatusSucceeded || gotAfterLate.StdoutBytes != 500 {
		t.Fatalf("late 202 running must NOT overwrite terminal succeeded or shrink counters: %+v applied=%v err=%v", gotAfterLate, appliedLate, err)
	}

	// 5. Confirmed running exec is NOT treated as uninitiated by RecoverPendingExecsOnStartup,
	// whereas unconfirmed starting exec IS promoted to unknown + write_fenced=1.
	const execRun = "33333333-3333-4333-8333-333333333332"
	bRun, err := store.BeginSandboxExec(ctx, sandbox.BeginExecParams{
		CallerID: "caller-a", SandboxID: sbID, OpKey: "op-run", ExecID: execRun,
		Argv: []string{"sleep", "10"}, StdinSHA256: daemonv1.EmptyBytesSHA256, TimeoutSeconds: 60, Now: now.Add(4 * time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ApplyObservedExecState(ctx, sbID, execRun, daemonv1.ExecState{
		ExecID: execRun, OpKey: "op-run", RequestFingerprint: bRun.Exec.RequestFingerprint,
		Status: daemonv1.ExecStatusRunning, Source: daemonv1.SourceSandbox, StartedAt: &startedStr,
	}, false, now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}

	const execUnconf = "33333333-3333-4333-8333-333333333333"
	if _, err := store.BeginSandboxExec(ctx, sandbox.BeginExecParams{
		CallerID: "caller-a", SandboxID: sbID, OpKey: "op-unconf", ExecID: execUnconf,
		Argv: []string{"true"}, StdinSHA256: daemonv1.EmptyBytesSHA256, TimeoutSeconds: 60, Now: now.Add(5 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	recCount, err := store.RecoverPendingExecsOnStartup(ctx, now.Add(6*time.Second))
	if err != nil || recCount != 1 {
		t.Fatalf("expected exactly 1 unconfirmed starting exec recovered, got %d err=%v", recCount, err)
	}
	runRow, _, _ := store.GetSandboxExecByID(ctx, "caller-a", sbID, execRun)
	if runRow.Status != sandbox.ExecStatusRunning || !runRow.DispatchConfirmed {
		t.Fatalf("confirmed running exec must NOT be promoted to unknown: %+v", runRow)
	}
	unconfRow, _, _ := store.GetSandboxExecByID(ctx, "caller-a", sbID, execUnconf)
	if unconfRow.Status != sandbox.ExecStatusUnknown || unconfRow.DispatchConfirmed || unconfRow.ConvergeDeadlineAt == "" {
		t.Fatalf("unconfirmed starting exec must become unknown with converge deadline: %+v", unconfRow)
	}
	sbAfterRec, _ := store.GetSandboxInternal(ctx, sbID)
	if !sbAfterRec.WriteFenced {
		t.Fatal("sandbox must be write_fenced after startup recovery of unconfirmed exec")
	}

	// 6. Shared write_fenced protection: resolving an upload must NOT clear write_fenced while execUnconf is still unknown!
	if _, err := store.db.ExecContext(ctx, `INSERT INTO sandbox_uploads (
		sandbox_id, caller_id, upload_key, attempt_id, request_fingerprint,
		mode, target, content_sha256, status, upload_deadline_at, created_at, updated_at
	) VALUES (?, 'caller-a', 'up-fence', 'att-fence', ?, 'file', '/work/workspace/a', ?, 'unknown', ?, ?, ?)`,
		sbID, upFP, sha1, deadlineStr, nowStr, nowStr); err != nil {
		t.Fatal(err)
	}
	if applied, err := store.CompleteUploadFailed(ctx, sbID, "up-fence", "att-fence", "", sandbox.UploadErrorNotReceived, true, now.Add(7*time.Second)); err != nil || !applied {
		t.Fatalf("CompleteUploadFailed failed: applied=%v err=%v", applied, err)
	}
	sbStillFenced, _ := store.GetSandboxInternal(ctx, sbID)
	if !sbStillFenced.WriteFenced {
		t.Fatal("upload completion MUST NOT clear write_fenced while an unconfirmed exec is still unknown")
	}
	// Resolving the last unconfirmed exec clears write_fenced cleanly.
	if _, applied, err := store.MarkExecNotStarted(ctx, sbID, execUnconf, "", true, now.Add(8*time.Second)); err != nil || !applied {
		t.Fatalf("MarkExecNotStarted failed: applied=%v err=%v", applied, err)
	}
	sbCleared, _ := store.GetSandboxInternal(ctx, sbID)
	if sbCleared.WriteFenced {
		t.Fatal("write_fenced should clear once both upload and exec pending rows are resolved")
	}

	// 7. Verify sensitive argv/env sentinels are NEVER stored anywhere in the SQLite file.
	if _, err := store.db.ExecContext(ctx, `PRAGMA wal_checkpoint(FULL)`); err != nil {
		t.Fatal(err)
	}
	dbBytes, err := os.ReadFile(copyPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(dbBytes, []byte(secretArgv)) || bytes.Contains(dbBytes, []byte(secretEnvVal)) {
		t.Fatal("SQLite database leaked sensitive argv or env values")
	}

	// 8. FinalizeSandboxTerminated + 24h retention purge cascades sandbox_execs.
	_, _ = store.TransitionSandboxTerminating(ctx, sbID, sandbox.StateReady, sandbox.ReasonDeletedByCaller, true, now.Add(10*time.Second))
	_ = store.MarkSandboxSecretCleaned(ctx, sbID, now.Add(10*time.Second))
	if applied, err := store.FinalizeSandboxTerminated(ctx, sbID, now.Add(10*time.Second)); err != nil || !applied {
		t.Fatalf("FinalizeSandboxTerminated failed: applied=%v err=%v", applied, err)
	}
	// Confirmed running exec became lost; already-succeeded exec stayed succeeded!
	runAfterTerm, _, _ := store.GetSandboxExecByID(ctx, "caller-a", sbID, execRun)
	doneAfterTerm, _, _ := store.GetSandboxExecByID(ctx, "caller-a", sbID, exec1)
	if runAfterTerm.Status != sandbox.ExecStatusLost || doneAfterTerm.Status != sandbox.ExecStatusSucceeded {
		t.Fatalf("unexpected post-termination exec states: run=%s done=%s", runAfterTerm.Status, doneAfterTerm.Status)
	}
	// Cross-caller lookup returns ErrNotFound.
	if _, _, err := store.GetSandboxExecByID(ctx, "caller-b", sbID, exec1); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for cross-caller exec lookup, got %v", err)
	}
	// After 24h retention, purge cascades sandbox_execs.
	purged, err := store.PurgeExpiredSandboxes(ctx, now.Add(sandbox.RetentionWindow+time.Minute))
	if err != nil || purged != 1 {
		t.Fatalf("expected 1 purged sandbox, got %d err=%v", purged, err)
	}
	if _, _, err := store.GetSandboxExecByID(ctx, "caller-a", sbID, exec1); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("expected cascaded ErrNotFound after purge, got %v", err)
	}
}
