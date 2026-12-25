package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

const sandboxUploadColumns = `sandbox_id, caller_id, upload_key, attempt_id, request_fingerprint,
 mode, target, content_sha256, status, source,
 compressed_bytes, uncompressed_bytes, entry_count,
 upload_deadline_at, committed_at, error_code, created_at, updated_at`

func scanSandboxUpload(row rowScanner) (sandbox.UploadRecord, error) {
	var u sandbox.UploadRecord
	var source, committedAt, errorCode sql.NullString
	if err := row.Scan(
		&u.SandboxID, &u.CallerID, &u.UploadKey, &u.AttemptID, &u.RequestFingerprint,
		&u.Mode, &u.Target, &u.ContentSHA256, &u.Status, &source,
		&u.CompressedBytes, &u.UncompressedBytes, &u.EntryCount,
		&u.UploadDeadlineAt, &committedAt, &errorCode, &u.CreatedAt, &u.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return sandbox.UploadRecord{}, sandbox.ErrNotFound
		}
		return sandbox.UploadRecord{}, fmt.Errorf("scan sandbox upload: %w", err)
	}
	u.Source = source.String
	u.CommittedAt = committedAt.String
	u.ErrorCode = errorCode.String
	return u, nil
}

// RecoverPendingUploadsOnStartup atomically promotes every leftover starting upload
// from a prior CP process into unknown and marks parent non-terminal sandboxes write_fenced.
func (s *Store) RecoverPendingUploadsOnStartup(ctx context.Context, now time.Time) (recovered int64, err error) {
	nowStr := sandbox.FormatTimestamp(now.UTC().Truncate(time.Second))
	err = s.withImmediateTx(ctx, func(q queryer) error {
		if _, err := q.ExecContext(ctx,
			`UPDATE sandboxes SET write_fenced = 1, updated_at = CASE WHEN state = ? THEN ? ELSE updated_at END
			 WHERE state IN (?, ?)
			   AND EXISTS (SELECT 1 FROM sandbox_uploads u WHERE u.sandbox_id = sandboxes.id AND u.status = ?)`,
			sandbox.StateReady, nowStr, sandbox.StateReady, sandbox.StateTerminating, sandbox.UploadStatusStarting); err != nil {
			return fmt.Errorf("fence sandboxes with starting uploads: %w", err)
		}
		res, err := q.ExecContext(ctx,
			`UPDATE sandbox_uploads SET status = ?, updated_at = ? WHERE status = ?`,
			sandbox.UploadStatusUnknown, nowStr, sandbox.UploadStatusStarting)
		if err != nil {
			return fmt.Errorf("promote starting uploads to unknown: %w", err)
		}
		recovered, _ = res.RowsAffected()
		return nil
	})
	return recovered, err
}

// BeginSandboxUpload atomically checks caller ownership, same-key idempotency (prior to
// live sandbox state), ready/writeFenced/single-pending-upload gates, and reserves
// status='starting' bound to params.AttemptID.
func (s *Store) BeginSandboxUpload(ctx context.Context, params sandbox.BeginUploadParams) (out sandbox.BeginUploadResult, err error) {
	if params.AttemptID == "" {
		return sandbox.BeginUploadResult{}, errors.New("begin sandbox upload requires non-empty attemptID")
	}
	nowUTC := params.Now.UTC().Truncate(time.Second)
	nowStr := sandbox.FormatTimestamp(nowUTC)
	err = s.withImmediateTx(ctx, func(q queryer) error {
		sb, lookupErr := scanSandbox(q.QueryRowContext(ctx,
			`SELECT `+sandboxColumns+` FROM sandboxes WHERE id = ? AND caller_id = ?`,
			params.SandboxID, params.CallerID))
		if lookupErr != nil {
			return lookupErr
		}

		existing, uErr := scanSandboxUpload(q.QueryRowContext(ctx,
			`SELECT `+sandboxUploadColumns+` FROM sandbox_uploads WHERE sandbox_id = ? AND upload_key = ?`,
			params.SandboxID, params.UploadKey))
		switch {
		case uErr == nil:
			if existing.CallerID != params.CallerID {
				return sandbox.ErrNotFound
			}
			if existing.RequestFingerprint != params.RequestFingerprint {
				return sandbox.ErrIdempotencyConflict
			}
			switch existing.Status {
			case sandbox.UploadStatusCommitted:
				out = sandbox.BeginUploadResult{
					Sandbox:         sb,
					Upload:          existing,
					ReplayCommitted: true,
				}
				return nil
			case sandbox.UploadStatusStarting:
				return sandbox.ErrUploadInProgress
			case sandbox.UploadStatusUnknown:
				return sandbox.ErrWriteFenced
			case sandbox.UploadStatusFailed:
				return sandbox.ErrUploadKeyFailed
			default:
				return sandbox.ErrWriteFenced
			}
		case !errors.Is(uErr, sandbox.ErrNotFound):
			return uErr
		}

		if sb.State != sandbox.StateReady {
			return sandbox.ErrInvalidState
		}
		if sb.WriteFenced {
			return sandbox.ErrWriteFenced
		}

		var pendingStatus string
		pErr := q.QueryRowContext(ctx,
			`SELECT status FROM sandbox_uploads WHERE sandbox_id = ? AND status IN (?, ?) LIMIT 1`,
			params.SandboxID, sandbox.UploadStatusStarting, sandbox.UploadStatusUnknown).Scan(&pendingStatus)
		if pErr == nil {
			if pendingStatus == sandbox.UploadStatusUnknown {
				return sandbox.ErrWriteFenced
			}
			return sandbox.ErrBusy
		} else if !errors.Is(pErr, sql.ErrNoRows) {
			return fmt.Errorf("check pending sandbox uploads: %w", pErr)
		}

		// Cross-check unconfirmed exec dispatch placeholder so upload and exec never double-dispatch.
		var pendingExecStatus string
		eErr := q.QueryRowContext(ctx,
			`SELECT status FROM sandbox_execs WHERE sandbox_id = ? AND dispatch_confirmed = 0 AND status IN (?, ?) LIMIT 1`,
			params.SandboxID, sandbox.ExecStatusStarting, sandbox.ExecStatusUnknown).Scan(&pendingExecStatus)
		if eErr == nil {
			if pendingExecStatus == sandbox.ExecStatusUnknown {
				return sandbox.ErrWriteFenced
			}
			return sandbox.ErrBusy
		} else if !errors.Is(eErr, sql.ErrNoRows) {
			return fmt.Errorf("check pending sandbox execs: %w", eErr)
		}

		if params.MaxPayloadBytes > 0 && params.ContentLength > params.MaxPayloadBytes {
			return sandbox.ErrPayloadTooLarge
		}

		sbDeadline, parseErr := time.Parse(time.RFC3339, sb.DeadlineAt)
		if parseErr != nil {
			return sandbox.ErrInvalidState
		}
		uploadDeadline := nowUTC.Add(params.UploadTimeout)
		if sbDeadline.Before(uploadDeadline) {
			uploadDeadline = sbDeadline
		}
		if !nowUTC.Before(uploadDeadline) {
			return sandbox.ErrInvalidState
		}
		uploadDeadlineStr := sandbox.FormatTimestamp(uploadDeadline)

		if _, err := q.ExecContext(ctx, `INSERT INTO sandbox_uploads (
			sandbox_id, caller_id, upload_key, attempt_id, request_fingerprint,
			mode, target, content_sha256, status,
			compressed_bytes, uncompressed_bytes, entry_count,
			upload_deadline_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, 0, ?, ?, ?)`,
			params.SandboxID, params.CallerID, params.UploadKey, params.AttemptID, params.RequestFingerprint,
			params.Mode, params.Target, params.ContentSHA256, sandbox.UploadStatusStarting,
			uploadDeadlineStr, nowStr, nowStr); err != nil {
			return fmt.Errorf("insert sandbox upload placeholder: %w", err)
		}

		out = sandbox.BeginUploadResult{
			Sandbox: sb,
			Upload: sandbox.UploadRecord{
				SandboxID:          params.SandboxID,
				CallerID:           params.CallerID,
				UploadKey:          params.UploadKey,
				AttemptID:          params.AttemptID,
				RequestFingerprint: params.RequestFingerprint,
				Mode:               params.Mode,
				Target:             params.Target,
				ContentSHA256:      params.ContentSHA256,
				Status:             sandbox.UploadStatusStarting,
				UploadDeadlineAt:   uploadDeadlineStr,
				CreatedAt:          nowStr,
				UpdatedAt:          nowStr,
			},
			ReplayCommitted: false,
		}
		return nil
	})
	return out, err
}

// GetSandboxUpload performs a caller-scoped pure SQLite lookup of an upload key
// alongside its parent sandbox row (for real-time contentAvailable).
func (s *Store) GetSandboxUpload(ctx context.Context, callerID, sandboxID, uploadKey string) (sandbox.UploadRecord, sandbox.Sandbox, error) {
	sb, err := s.GetSandbox(ctx, callerID, sandboxID)
	if err != nil {
		return sandbox.UploadRecord{}, sandbox.Sandbox{}, err
	}
	u, err := scanSandboxUpload(s.db.QueryRowContext(ctx,
		`SELECT `+sandboxUploadColumns+` FROM sandbox_uploads WHERE sandbox_id = ? AND upload_key = ? AND caller_id = ?`,
		sandboxID, uploadKey, callerID))
	if err != nil {
		return sandbox.UploadRecord{}, sandbox.Sandbox{}, err
	}
	return u, sb, nil
}

// GetPendingSandboxUpload returns the single pending (starting/unknown) upload for a sandbox, if any.
func (s *Store) GetPendingSandboxUpload(ctx context.Context, sandboxID string) (sandbox.UploadRecord, bool, error) {
	u, err := scanSandboxUpload(s.db.QueryRowContext(ctx,
		`SELECT `+sandboxUploadColumns+` FROM sandbox_uploads WHERE sandbox_id = ? AND status IN (?, ?) LIMIT 1`,
		sandboxID, sandbox.UploadStatusStarting, sandbox.UploadStatusUnknown))
	if err != nil {
		if errors.Is(err, sandbox.ErrNotFound) {
			return sandbox.UploadRecord{}, false, nil
		}
		return sandbox.UploadRecord{}, false, err
	}
	return u, true, nil
}

// RollbackStartingUpload deletes ONLY the exact starting placeholder matching attemptID.
// Never deletes a reused key's newer attempt or an unknown/committed/failed row.
func (s *Store) RollbackStartingUpload(ctx context.Context, sandboxID, uploadKey, attemptID string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM sandbox_uploads WHERE sandbox_id = ? AND upload_key = ? AND attempt_id = ? AND status = ?`,
		sandboxID, uploadKey, attemptID, sandbox.UploadStatusStarting)
	if err != nil {
		return false, fmt.Errorf("rollback starting sandbox upload: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// CompleteUploadCommitted atomically transitions a starting/unknown upload matching
// attemptID on a non-terminal sandbox to committed. Returns applied=false if the row
// was already finalized, superseded by another attempt, or the sandbox already reached
// a terminal state (never mutates terminated/cancelled sandboxes).
func (s *Store) CompleteUploadCommitted(ctx context.Context, sandboxID, uploadKey, attemptID string, receipt daemonv1.UploadState, clearFence bool, now time.Time) (applied bool, err error) {
	nowStr := sandbox.FormatTimestamp(now.UTC().Truncate(time.Second))
	committedAt := nowStr
	if receipt.CommittedAt != nil && *receipt.CommittedAt != "" {
		committedAt = *receipt.CommittedAt
	}
	err = s.withImmediateTx(ctx, func(q queryer) error {
		res, err := q.ExecContext(ctx, `UPDATE sandbox_uploads SET
			status = ?,
			source = ?,
			compressed_bytes = ?,
			uncompressed_bytes = ?,
			entry_count = ?,
			committed_at = ?,
			error_code = NULL,
			updated_at = ?
		 WHERE sandbox_id = ? AND upload_key = ? AND attempt_id = ?
		   AND status IN (?, ?)
		   AND EXISTS (SELECT 1 FROM sandboxes s WHERE s.id = sandbox_uploads.sandbox_id AND s.state NOT IN (?, ?))`,
			sandbox.UploadStatusCommitted,
			nullableString(receipt.Source),
			receipt.CompressedBytes,
			receipt.UncompressedBytes,
			receipt.EntryCount,
			committedAt,
			nowStr,
			sandboxID, uploadKey, attemptID,
			sandbox.UploadStatusStarting, sandbox.UploadStatusUnknown,
			sandbox.StateTerminated, sandbox.StateCancelled)
		if err != nil {
			return fmt.Errorf("complete committed sandbox upload: %w", err)
		}
		n, _ := res.RowsAffected()
		if n != 1 {
			return nil
		}
		applied = true
		if clearFence {
			if err := clearSandboxWriteFenceIfCleanLocked(ctx, q, sandboxID, nowStr); err != nil {
				return fmt.Errorf("clear sandbox write fence after upload commit: %w", err)
			}
		}
		return nil
	})
	return applied, err
}

// CompleteUploadFailed atomically transitions a starting/unknown upload matching
// attemptID on a non-terminal sandbox to failed. Never overwrites committed rows or
// mutates terminated/cancelled sandboxes.
func (s *Store) CompleteUploadFailed(ctx context.Context, sandboxID, uploadKey, attemptID, source, errorCode string, clearFence bool, now time.Time) (applied bool, err error) {
	nowStr := sandbox.FormatTimestamp(now.UTC().Truncate(time.Second))
	err = s.withImmediateTx(ctx, func(q queryer) error {
		res, err := q.ExecContext(ctx, `UPDATE sandbox_uploads SET
			status = ?,
			source = ?,
			error_code = ?,
			updated_at = ?
		 WHERE sandbox_id = ? AND upload_key = ? AND attempt_id = ?
		   AND status IN (?, ?)
		   AND EXISTS (SELECT 1 FROM sandboxes s WHERE s.id = sandbox_uploads.sandbox_id AND s.state NOT IN (?, ?))`,
			sandbox.UploadStatusFailed,
			nullableString(source),
			nullableString(errorCode),
			nowStr,
			sandboxID, uploadKey, attemptID,
			sandbox.UploadStatusStarting, sandbox.UploadStatusUnknown,
			sandbox.StateTerminated, sandbox.StateCancelled)
		if err != nil {
			return fmt.Errorf("complete failed sandbox upload: %w", err)
		}
		n, _ := res.RowsAffected()
		if n != 1 {
			return nil
		}
		applied = true
		if clearFence {
			if err := clearSandboxWriteFenceIfCleanLocked(ctx, q, sandboxID, nowStr); err != nil {
				return fmt.Errorf("clear sandbox write fence after upload failure: %w", err)
			}
		}
		return nil
	})
	return applied, err
}

// MarkUploadUnknownAndFence atomically transitions starting -> unknown ONLY for the
// exact attemptID and sets sandboxes.write_fenced=1 on non-terminal sandboxes.
// Returns applied=true only when this exact attemptID was promoted from starting -> unknown
// (so callers never probe an absent or reused key).
func (s *Store) MarkUploadUnknownAndFence(ctx context.Context, sandboxID, uploadKey, attemptID string, now time.Time) (applied bool, err error) {
	nowStr := sandbox.FormatTimestamp(now.UTC().Truncate(time.Second))
	err = s.withImmediateTx(ctx, func(q queryer) error {
		res, err := q.ExecContext(ctx,
			`UPDATE sandbox_uploads SET status = ?, updated_at = ?
			 WHERE sandbox_id = ? AND upload_key = ? AND attempt_id = ? AND status = ?
			   AND EXISTS (SELECT 1 FROM sandboxes s WHERE s.id = sandbox_uploads.sandbox_id AND s.state NOT IN (?, ?))`,
			sandbox.UploadStatusUnknown, nowStr, sandboxID, uploadKey, attemptID, sandbox.UploadStatusStarting,
			sandbox.StateTerminated, sandbox.StateCancelled)
		if err != nil {
			return fmt.Errorf("mark sandbox upload unknown: %w", err)
		}
		n, _ := res.RowsAffected()
		if n != 1 {
			return nil
		}
		applied = true
		if _, err := q.ExecContext(ctx,
			`UPDATE sandboxes SET write_fenced = 1, updated_at = CASE WHEN state = ? THEN ? ELSE updated_at END
			 WHERE id = ? AND state IN (?, ?)`,
			sandbox.StateReady, nowStr, sandboxID, sandbox.StateReady, sandbox.StateTerminating); err != nil {
			return fmt.Errorf("fence sandbox for unknown upload: %w", err)
		}
		return nil
	})
	return applied, err
}

// ExpirePendingUploadAndTerminate atomically verifies that the exact (uploadKey, attemptID)
// row is still pending (starting/unknown) on a ready sandbox, promotes starting->unknown if
// needed, sets write_fenced=1, and transitions the sandbox ready->terminating (preserving any
// earlier termination_reason). Returns applied=false if the attempt was already resolved or
// replaced, so a stale snapshot can NEVER terminate a sandbox serving a newer upload.
func (s *Store) ExpirePendingUploadAndTerminate(ctx context.Context, sandboxID, uploadKey, attemptID, reason string, now time.Time) (applied bool, err error) {
	nowStr := sandbox.FormatTimestamp(now.UTC().Truncate(time.Second))
	err = s.withImmediateTx(ctx, func(q queryer) error {
		var curStatus string
		if qErr := q.QueryRowContext(ctx,
			`SELECT status FROM sandbox_uploads
			 WHERE sandbox_id = ? AND upload_key = ? AND attempt_id = ? AND status IN (?, ?)`,
			sandboxID, uploadKey, attemptID, sandbox.UploadStatusStarting, sandbox.UploadStatusUnknown).Scan(&curStatus); qErr != nil {
			if errors.Is(qErr, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("check pending upload before expiration: %w", qErr)
		}
		res, err := q.ExecContext(ctx,
			`UPDATE sandboxes SET
				state = ?,
				write_fenced = 1,
				termination_reason = COALESCE(termination_reason, ?),
				updated_at = ?
			 WHERE id = ? AND state = ?`,
			sandbox.StateTerminating, nullableString(reason), nowStr, sandboxID, sandbox.StateReady)
		if err != nil {
			return fmt.Errorf("transition ready sandbox terminating on upload expiry: %w", err)
		}
		n, _ := res.RowsAffected()
		if n != 1 {
			return nil
		}
		if curStatus == sandbox.UploadStatusStarting {
			if _, err := q.ExecContext(ctx,
				`UPDATE sandbox_uploads SET status = ?, updated_at = ?
				 WHERE sandbox_id = ? AND upload_key = ? AND attempt_id = ? AND status = ?`,
				sandbox.UploadStatusUnknown, nowStr, sandboxID, uploadKey, attemptID, sandbox.UploadStatusStarting); err != nil {
				return fmt.Errorf("promote expired starting upload to unknown: %w", err)
			}
		}
		applied = true
		return nil
	})
	return applied, err
}

// MarkSandboxStartingUploadsUnknown transitions any remaining starting upload rows
// for a non-terminal sandbox to unknown (used when the Pod is confirmed gone/terminated).
func (s *Store) MarkSandboxStartingUploadsUnknown(ctx context.Context, sandboxID string, now time.Time) error {
	nowStr := sandbox.FormatTimestamp(now.UTC().Truncate(time.Second))
	_, err := s.db.ExecContext(ctx,
		`UPDATE sandbox_uploads SET status = ?, updated_at = ?
		 WHERE sandbox_id = ? AND status = ?`,
		sandbox.UploadStatusUnknown, nowStr, sandboxID, sandbox.UploadStatusStarting)
	if err != nil {
		return fmt.Errorf("mark sandbox starting uploads unknown: %w", err)
	}
	return nil
}
