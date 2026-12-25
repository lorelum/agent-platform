package sqlite

import (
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

func TestSandboxUploadsMigrationV54ToV55AndInvariants(t *testing.T) {
	ctx := context.Background()
	srcPath := filepath.Join(t.TempDir(), "v54.db")
	rawDB, err := sql.Open("sqlite", srcPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	migrations, err := migrationProvider(rawDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.UpTo(ctx, 54); err != nil {
		t.Fatal(err)
	}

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
		'11111111-1111-4111-8111-111111111111', 'caller-a', 'ck-v54',
		'sha256:1111111111111111111111111111111111111111111111111111111111111111', 'cid-1',
		'{"resourceProfile":"standard","network":"none","queueTimeoutSeconds":300,"provisioningTimeoutSeconds":120,"idleTimeoutSeconds":300,"ttlSeconds":1800}',
		'ubuntu-node-offline', 'none', 'standard',
		'{"name":"ubuntu-node-offline","platform":"linux/amd64","imageDigest":"img","daemonImageDigest":"dimg","uid":1000,"gid":1000,"defaultWorkdir":"/work/workspace","cpuMillis":2000,"memoryMiB":4096,"ephemeralStorageMiB":4096,"workVolumeMiB":4096}',
		'{}', '{}', 300, 120, 300, 1800,
		'ready', 0, ?, ?, ?, ?, ?, ?,
		'sbx-11111111-1111-4111-8111-111111111111-tls', 'sec-uid-1', 'succeeded', 0,
		'sbx-11111111-1111-4111-8111-111111111111', 'pod-uid-1', 'succeeded', 0, ?
	)`, nowStr, "2026-12-24T12:05:00Z", nowStr, "2026-12-24T12:02:00Z", nowStr, deadlineStr, nowStr); err != nil {
		t.Fatalf("seed v54 sandbox: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	// Copy v54 DB and upgrade via real production Open() path.
	copyPath := filepath.Join(t.TempDir(), "upgraded-v55.db")
	rawBytes, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copyPath, rawBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, copyPath)
	if err != nil {
		t.Fatalf("production Open() v54->v55 failed: %v", err)
	}
	defer store.Close()

	const sbID = "11111111-1111-4111-8111-111111111111"
	sb, err := store.GetSandbox(ctx, "caller-a", sbID)
	if err != nil || sb.State != sandbox.StateReady || sb.PodUID != "pod-uid-1" {
		t.Fatalf("v54 sandbox altered during upgrade: %+v err=%v", sb, err)
	}

	now := time.Date(2026, 12, 24, 12, 1, 0, 0, time.UTC)
	sha1 := "4b227777d4dd1fc61c6f884f48641d02b4d121d3fd328cb08b5531fcacdabf8a"
	fp1, err := sandbox.ComputeUploadFingerprint(sha1, daemonv1.UploadModeDirectory, "/work/workspace")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Reserve starting upload without setting sandboxes.write_fenced.
	res, err := store.BeginSandboxUpload(ctx, sandbox.BeginUploadParams{
		CallerID:           "caller-a",
		SandboxID:          sbID,
		UploadKey:          "up-1",
		AttemptID:          "att-1",
		RequestFingerprint: fp1,
		Mode:               daemonv1.UploadModeDirectory,
		Target:             "/work/workspace",
		ContentSHA256:      sha1,
		UploadTimeout:      5 * time.Minute,
		Now:                now,
	})
	if err != nil || res.ReplayCommitted || res.Upload.Status != sandbox.UploadStatusStarting {
		t.Fatalf("BeginSandboxUpload failed: %+v err=%v", res, err)
	}
	sb, _ = store.GetSandboxInternal(ctx, sbID)
	if sb.WriteFenced {
		t.Fatal("normal starting upload must NOT set sandboxes.write_fenced")
	}

	// 2. Concurrent same key -> ErrUploadInProgress; different key -> ErrBusy.
	if _, err := store.BeginSandboxUpload(ctx, sandbox.BeginUploadParams{
		CallerID: "caller-a", SandboxID: sbID, UploadKey: "up-1", AttemptID: "att-dup", RequestFingerprint: fp1,
		Mode: daemonv1.UploadModeDirectory, Target: "/work/workspace", ContentSHA256: sha1,
		UploadTimeout: 5 * time.Minute, Now: now,
	}); !errors.Is(err, sandbox.ErrUploadInProgress) {
		t.Fatalf("expected ErrUploadInProgress, got %v", err)
	}
	if _, err := store.BeginSandboxUpload(ctx, sandbox.BeginUploadParams{
		CallerID: "caller-a", SandboxID: sbID, UploadKey: "up-2", AttemptID: "att-2", RequestFingerprint: fp1,
		Mode: daemonv1.UploadModeDirectory, Target: "/work/workspace", ContentSHA256: sha1,
		UploadTimeout: 5 * time.Minute, Now: now,
	}); !errors.Is(err, sandbox.ErrBusy) {
		t.Fatalf("expected ErrBusy for different key while starting, got %v", err)
	}

	// 3. Startup recovery atomically promotes starting -> unknown and sets write_fenced=1.
	n, err := store.RecoverPendingUploadsOnStartup(ctx, now.Add(time.Second))
	if err != nil || n != 1 {
		t.Fatalf("expected 1 recovered upload, got n=%d err=%v", n, err)
	}
	sb, _ = store.GetSandboxInternal(ctx, sbID)
	u, _, err := store.GetSandboxUpload(ctx, "caller-a", sbID, "up-1")
	if err != nil || !sb.WriteFenced || u.Status != sandbox.UploadStatusUnknown {
		t.Fatalf("expected writeFenced=true and upload=unknown after startup recovery, sb=%+v u=%+v err=%v", sb, u, err)
	}
	if _, err := store.BeginSandboxUpload(ctx, sandbox.BeginUploadParams{
		CallerID: "caller-a", SandboxID: sbID, UploadKey: "up-2", AttemptID: "att-3", RequestFingerprint: fp1,
		Mode: daemonv1.UploadModeDirectory, Target: "/work/workspace", ContentSHA256: sha1,
		UploadTimeout: 5 * time.Minute, Now: now,
	}); !errors.Is(err, sandbox.ErrWriteFenced) {
		t.Fatalf("expected ErrWriteFenced after startup recovery, got %v", err)
	}

	// 4. Wrong attemptID CAS MUST return applied=false; matching attemptID commits and clears fence;
	//    late failed calls cannot overwrite committed.
	committedAt := sandbox.FormatTimestamp(now.Add(2 * time.Second))
	receipt := daemonv1.UploadState{
		UploadKey: "up-1", Mode: daemonv1.UploadModeDirectory, Target: "/work/workspace",
		ContentSHA256: sha1, Status: daemonv1.UploadStatusCommitted, Source: daemonv1.SourceSandbox,
		CompressedBytes: 128, UncompressedBytes: 256, EntryCount: 2, CommittedAt: &committedAt,
	}
	if applied, err := store.CompleteUploadCommitted(ctx, sbID, "up-1", "wrong-attempt", receipt, true, now.Add(2*time.Second)); err != nil || applied {
		t.Fatalf("wrong attemptID must not apply: applied=%v err=%v", applied, err)
	}
	if applied, err := store.CompleteUploadCommitted(ctx, sbID, "up-1", "att-1", receipt, true, now.Add(2*time.Second)); err != nil || !applied {
		t.Fatalf("matching attemptID commit failed: applied=%v err=%v", applied, err)
	}
	if applied, err := store.CompleteUploadFailed(ctx, sbID, "up-1", "att-1", daemonv1.SourceSandbox, "SANDBOX_DIGEST_MISMATCH", false, now.Add(3*time.Second)); err != nil || applied {
		t.Fatalf("late failed call must not overwrite committed: applied=%v err=%v", applied, err)
	}
	u, sb, err = store.GetSandboxUpload(ctx, "caller-a", sbID, "up-1")
	if err != nil || u.Status != sandbox.UploadStatusCommitted || sb.WriteFenced {
		t.Fatalf("committed upload overwritten or fence not cleared: u=%+v fenced=%v", u, sb.WriteFenced)
	}

	// 5. FinalizeSandboxTerminated atomically converts any remaining starting upload to unknown,
	//    blocks post-termination mutation of unknown uploads, preserves committed receipts for 24h,
	//    and PurgeExpiredSandboxes cascades deletion.
	fp2, _ := sandbox.ComputeUploadFingerprint(sha1, daemonv1.UploadModeFile, "/work/workspace/a.txt")
	if _, err := store.BeginSandboxUpload(ctx, sandbox.BeginUploadParams{
		CallerID: "caller-a", SandboxID: sbID, UploadKey: "up-leftover", AttemptID: "att-leftover", RequestFingerprint: fp2,
		Mode: daemonv1.UploadModeFile, Target: "/work/workspace/a.txt", ContentSHA256: sha1,
		UploadTimeout: 2 * time.Minute, Now: now.Add(5 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	_, _ = store.TransitionSandboxTerminating(ctx, sbID, sandbox.StateReady, sandbox.ReasonDeletedByCaller, true, now.Add(6*time.Second))
	_ = store.MarkSandboxSecretCleaned(ctx, sbID, now.Add(6*time.Second))
	applied, err := store.FinalizeSandboxTerminated(ctx, sbID, now.Add(7*time.Second))
	if err != nil || !applied {
		t.Fatalf("FinalizeSandboxTerminated failed: applied=%v err=%v", applied, err)
	}
	// Post-termination late commit/fail MUST return applied=false and leave unknown intact!
	if lateApplied, err := store.CompleteUploadCommitted(ctx, sbID, "up-leftover", "att-leftover", receipt, false, now.Add(8*time.Second)); err != nil || lateApplied {
		t.Fatalf("post-termination commit must not mutate terminated sandbox upload: applied=%v err=%v", lateApplied, err)
	}
	if lateApplied, err := store.CompleteUploadFailed(ctx, sbID, "up-leftover", "att-leftover", daemonv1.SourceSandbox, "SANDBOX_DIGEST_MISMATCH", false, now.Add(8*time.Second)); err != nil || lateApplied {
		t.Fatalf("post-termination fail must not mutate terminated sandbox upload: applied=%v err=%v", lateApplied, err)
	}
	uLeft, sbTerm, err := store.GetSandboxUpload(ctx, "caller-a", sbID, "up-leftover")
	if err != nil || uLeft.Status != sandbox.UploadStatusUnknown || sbTerm.State != sandbox.StateTerminated {
		t.Fatalf("expected leftover starting upload finalized as unknown, got u=%+v sb.State=%s err=%v", uLeft, sbTerm.State, err)
	}
	uCommitted, _, err := store.GetSandboxUpload(ctx, "caller-a", sbID, "up-1")
	if err != nil || uCommitted.Status != sandbox.UploadStatusCommitted {
		t.Fatalf("committed receipt lost after termination: %+v err=%v", uCommitted, err)
	}

	// Purge after 24h must cascade-delete sandbox_uploads rows too.
	purged, err := store.PurgeExpiredSandboxes(ctx, now.Add(25*time.Hour))
	if err != nil || purged != 1 {
		t.Fatalf("expected 1 purged sandbox, got %d err=%v", purged, err)
	}
	var remainingUploads int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sandbox_uploads WHERE sandbox_id = ?`, sbID).Scan(&remainingUploads); err != nil || remainingUploads != 0 {
		t.Fatalf("expected cascade delete of sandbox_uploads, got remaining=%d err=%v", remainingUploads, err)
	}
}
