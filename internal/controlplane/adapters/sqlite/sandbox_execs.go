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

const sandboxExecColumns = `exec_id, sandbox_id, caller_id, op_key, request_fingerprint,
 cwd, timeout_seconds, inject_gateway, status, source,
 exit_code, signal, timed_out, terminated_by,
 stdout_bytes, stdout_retained_bytes, stdout_truncated,
 stderr_bytes, stderr_retained_bytes, stderr_truncated,
 reap_clean, dispatch_confirmed, converge_deadline_at,
 created_at, started_at, finished_at, error_code, updated_at`

func (s *Store) ListSandboxExecs(ctx context.Context, callerID, sandboxID string, limit int, token string) ([]sandbox.ExecRecord, string, error) {
	if limit < 1 || limit > sandbox.MaxListLimit {
		return nil, "", sandbox.ErrInvalidArgument
	}
	query := `SELECT ` + sandboxExecColumns + ` FROM sandbox_execs WHERE sandbox_id = ? AND caller_id = ?`
	args := []any{sandboxID, callerID}
	if token != "" {
		cursor, err := decodeSandboxCursor(token)
		if err != nil {
			return nil, "", err
		}
		at, err := time.Parse(time.RFC3339, cursor.CreatedAt)
		if err != nil || sandbox.FormatTimestamp(at) != cursor.CreatedAt || !daemonv1.IsValidExecID(cursor.ID) {
			return nil, "", sandbox.ErrInvalidArgument
		}
		query += ` AND (created_at, exec_id) < (?, ?)`
		args = append(args, cursor.CreatedAt, cursor.ID)
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY created_at DESC, exec_id DESC LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return nil, "", fmt.Errorf("list sandbox execs: %w", err)
	}
	defer rows.Close()
	var records []sandbox.ExecRecord
	for rows.Next() {
		if len(records) == limit {
			last := records[limit-1]
			next, err := encodeSandboxCursor(sandboxCursor{CreatedAt: last.CreatedAt, ID: last.ExecID})
			return records, next, err
		}
		record, err := scanSandboxExec(rows)
		if err != nil {
			return nil, "", err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("iterate sandbox execs: %w", err)
	}
	return records, "", nil
}

func scanSandboxExec(row rowScanner) (sandbox.ExecRecord, error) {
	var e sandbox.ExecRecord
	var injectGw, timedOut, stdoutTrunc, stderrTrunc, dispatchConfirmed int
	var exitCode, sig, reapClean sql.NullInt64
	var termBy, convergeAt, startedAt, finishedAt, errCode sql.NullString
	if err := row.Scan(
		&e.ExecID, &e.SandboxID, &e.CallerID, &e.OpKey, &e.RequestFingerprint,
		&e.Cwd, &e.TimeoutSeconds, &injectGw, &e.Status, &e.Source,
		&exitCode, &sig, &timedOut, &termBy,
		&e.StdoutBytes, &e.StdoutRetainedBytes, &stdoutTrunc,
		&e.StderrBytes, &e.StderrRetainedBytes, &stderrTrunc,
		&reapClean, &dispatchConfirmed, &convergeAt,
		&e.CreatedAt, &startedAt, &finishedAt, &errCode, &e.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return sandbox.ExecRecord{}, sandbox.ErrNotFound
		}
		return sandbox.ExecRecord{}, fmt.Errorf("scan sandbox exec: %w", err)
	}
	e.InjectGateway = injectGw == 1
	e.TimedOut = timedOut == 1
	e.StdoutTruncated = stdoutTrunc == 1
	e.StderrTruncated = stderrTrunc == 1
	e.DispatchConfirmed = dispatchConfirmed == 1
	if exitCode.Valid {
		v := int(exitCode.Int64)
		e.ExitCode = &v
	}
	if sig.Valid {
		v := int(sig.Int64)
		e.Signal = &v
	}
	if reapClean.Valid {
		v := reapClean.Int64 == 1
		e.ReapClean = &v
	}
	e.TerminatedBy = termBy.String
	e.ConvergeDeadlineAt = convergeAt.String
	e.StartedAt = startedAt.String
	e.FinishedAt = finishedAt.String
	e.ErrorCode = errCode.String
	return e, nil
}

func nullableIntPtr(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullableBoolPtr(p *bool) any {
	if p == nil {
		return nil
	}
	if *p {
		return 1
	}
	return 0
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// RecoverPendingExecsOnStartup atomically promotes every leftover UNCONFIRMED
// starting exec (dispatch_confirmed = 0) from a prior CP process into unknown
// and sets parent non-terminal sandboxes write_fenced = 1. Already-confirmed
// starting/running execs (dispatch_confirmed = 1) are NOT treated as uninitiated.
func (s *Store) RecoverPendingExecsOnStartup(ctx context.Context, now time.Time) (recovered int64, err error) {
	nowUTC := now.UTC().Truncate(time.Second)
	nowStr := sandbox.FormatTimestamp(nowUTC)
	convergeStr := sandbox.FormatTimestamp(nowUTC.Add(sandbox.DefaultExecConvergeGrace))
	err = s.withImmediateTx(ctx, func(q queryer) error {
		if _, err := q.ExecContext(ctx,
			`UPDATE sandboxes SET write_fenced = 1, updated_at = CASE WHEN state = ? THEN ? ELSE updated_at END
			 WHERE state IN (?, ?)
			   AND EXISTS (
			       SELECT 1 FROM sandbox_execs e
			       WHERE e.sandbox_id = sandboxes.id AND e.dispatch_confirmed = 0 AND e.status = ?
			   )`,
			sandbox.StateReady, nowStr, sandbox.StateReady, sandbox.StateTerminating, sandbox.ExecStatusStarting); err != nil {
			return fmt.Errorf("fence sandboxes with unconfirmed starting execs: %w", err)
		}
		res, err := q.ExecContext(ctx,
			`UPDATE sandbox_execs SET
				status = ?,
				converge_deadline_at = COALESCE(
					converge_deadline_at,
					(SELECT CASE
						WHEN s.deadline_at IS NOT NULL AND s.deadline_at < ? THEN s.deadline_at
						ELSE ?
					 END FROM sandboxes s WHERE s.id = sandbox_execs.sandbox_id)
				),
				updated_at = ?
			 WHERE dispatch_confirmed = 0 AND status = ?`,
			sandbox.ExecStatusUnknown, convergeStr, convergeStr, nowStr, sandbox.ExecStatusStarting)
		if err != nil {
			return fmt.Errorf("promote unconfirmed starting execs to unknown: %w", err)
		}
		recovered, _ = res.RowsAffected()
		return nil
	})
	return recovered, err
}

// BeginSandboxExec atomically verifies ownership, computes canonical fingerprint
// using frozen template defaultWorkdir when cwd is omitted, handles same-key
// replay/conflict BEFORE sandbox state/fence/capability checks, cross-checks
// upload & exec dispatch placeholders, and inserts a minimal starting intent.
func (s *Store) BeginSandboxExec(ctx context.Context, params sandbox.BeginExecParams) (out sandbox.BeginExecResult, err error) {
	if params.ExecID == "" {
		return sandbox.BeginExecResult{}, errors.New("begin sandbox exec requires non-empty execID")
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

		cwd := sb.TemplateSnapshot.DefaultWorkdir
		if params.Cwd != nil {
			cwd = *params.Cwd
		}
		normCwd, cwdErr := daemonv1.NormalizeExecCwd(cwd)
		if cwdErr != nil {
			return &sandbox.ValidationError{Message: cwdErr.Error()}
		}

		fp, fpErr := sandbox.ComputeExecFingerprint(params.Argv, normCwd, params.Env, params.StdinSHA256, params.TimeoutSeconds, params.InjectGateway)
		if fpErr != nil {
			return fpErr
		}

		existing, eErr := scanSandboxExec(q.QueryRowContext(ctx,
			`SELECT `+sandboxExecColumns+` FROM sandbox_execs WHERE sandbox_id = ? AND op_key = ?`,
			params.SandboxID, params.OpKey))
		switch {
		case eErr == nil:
			if existing.CallerID != params.CallerID {
				return sandbox.ErrNotFound
			}
			if existing.RequestFingerprint != fp {
				return sandbox.ErrIdempotencyConflict
			}
			out = sandbox.BeginExecResult{
				Sandbox: sb,
				Exec:    existing,
				Replay:  true,
			}
			return nil
		case !errors.Is(eErr, sandbox.ErrNotFound):
			return eErr
		}

		// New opKey: now check sandbox state, write fence, capability, and dispatch mutex.
		if sb.State != sandbox.StateReady {
			return sandbox.ErrInvalidState
		}
		limit := params.MaxExecTimeoutSeconds
		if limit == 0 {
			limit = daemonv1.LegacyExecMaxTimeoutSeconds
		}
		if params.TimeoutSeconds > min(limit, sb.DaemonExecMaxTimeoutSeconds) {
			return &sandbox.ValidationError{Message: "timeoutSeconds exceeds sandbox execMaxTimeoutSeconds"}
		}
		if sb.WriteFenced {
			return sandbox.ErrWriteFenced
		}
		if params.InjectGateway {
			if !daemonv1.NetworkRequiresGateway(sb.Network) {
				return sandbox.ErrInjectGatewayDisallowed
			}
			if params.ValidateGatewayInject != nil {
				caller, err := activeCaller(ctx, q, sb.CallerID)
				if err != nil {
					return err
				}
				if err := params.ValidateGatewayInject(sb, caller); err != nil {
					return err
				}
			}
		}

		// Cross-check pending upload placeholder.
		var pendingUploadStatus string
		uErr := q.QueryRowContext(ctx,
			`SELECT status FROM sandbox_uploads WHERE sandbox_id = ? AND status IN (?, ?) LIMIT 1`,
			params.SandboxID, sandbox.UploadStatusStarting, sandbox.UploadStatusUnknown).Scan(&pendingUploadStatus)
		if uErr == nil {
			if pendingUploadStatus == sandbox.UploadStatusUnknown {
				return sandbox.ErrWriteFenced
			}
			return sandbox.ErrBusy
		} else if !errors.Is(uErr, sql.ErrNoRows) {
			return fmt.Errorf("check pending uploads before exec: %w", uErr)
		}

		// Cross-check unconfirmed pending exec placeholder.
		var pendingExecStatus string
		pErr := q.QueryRowContext(ctx,
			`SELECT status FROM sandbox_execs WHERE sandbox_id = ? AND dispatch_confirmed = 0 AND status IN (?, ?) LIMIT 1`,
			params.SandboxID, sandbox.ExecStatusStarting, sandbox.ExecStatusUnknown).Scan(&pendingExecStatus)
		if pErr == nil {
			if pendingExecStatus == sandbox.ExecStatusUnknown {
				return sandbox.ErrWriteFenced
			}
			return sandbox.ErrBusy
		} else if !errors.Is(pErr, sql.ErrNoRows) {
			return fmt.Errorf("check pending execs before exec: %w", pErr)
		}

		sbDeadline, parseErr := time.Parse(time.RFC3339, sb.DeadlineAt)
		if parseErr != nil || !nowUTC.Before(sbDeadline) {
			return sandbox.ErrInvalidState
		}

		if _, err := q.ExecContext(ctx, `INSERT INTO sandbox_execs (
			exec_id, sandbox_id, caller_id, op_key, request_fingerprint,
			cwd, timeout_seconds, inject_gateway, status, source,
			timed_out, stdout_bytes, stdout_retained_bytes, stdout_truncated,
			stderr_bytes, stderr_retained_bytes, stderr_truncated,
			dispatch_confirmed, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, 0, 0, 0, 0, 0, 0, ?, ?)`,
			params.ExecID, params.SandboxID, params.CallerID, params.OpKey, fp,
			normCwd, params.TimeoutSeconds, boolToInt(params.InjectGateway), sandbox.ExecStatusStarting, daemonv1.SourceSandbox,
			nowStr, nowStr); err != nil {
			return fmt.Errorf("insert sandbox exec placeholder: %w", err)
		}

		out = sandbox.BeginExecResult{
			Sandbox: sb,
			Exec: sandbox.ExecRecord{
				ExecID:             params.ExecID,
				SandboxID:          params.SandboxID,
				CallerID:           params.CallerID,
				OpKey:              params.OpKey,
				RequestFingerprint: fp,
				Cwd:                normCwd,
				TimeoutSeconds:     params.TimeoutSeconds,
				InjectGateway:      params.InjectGateway,
				Status:             sandbox.ExecStatusStarting,
				Source:             daemonv1.SourceSandbox,
				DispatchConfirmed:  false,
				CreatedAt:          nowStr,
				UpdatedAt:          nowStr,
			},
			Replay: false,
		}
		return nil
	})
	return out, err
}

func (s *Store) GetSandboxExecByID(ctx context.Context, callerID, sandboxID, execID string) (sandbox.ExecRecord, sandbox.Sandbox, error) {
	sb, err := s.GetSandbox(ctx, callerID, sandboxID)
	if err != nil {
		return sandbox.ExecRecord{}, sandbox.Sandbox{}, err
	}
	e, err := scanSandboxExec(s.db.QueryRowContext(ctx,
		`SELECT `+sandboxExecColumns+` FROM sandbox_execs WHERE sandbox_id = ? AND exec_id = ? AND caller_id = ?`,
		sandboxID, execID, callerID))
	if err != nil {
		return sandbox.ExecRecord{}, sandbox.Sandbox{}, err
	}
	return e, sb, nil
}

func (s *Store) GetSandboxExecByKey(ctx context.Context, callerID, sandboxID, opKey string) (sandbox.ExecRecord, sandbox.Sandbox, error) {
	sb, err := s.GetSandbox(ctx, callerID, sandboxID)
	if err != nil {
		return sandbox.ExecRecord{}, sandbox.Sandbox{}, err
	}
	e, err := scanSandboxExec(s.db.QueryRowContext(ctx,
		`SELECT `+sandboxExecColumns+` FROM sandbox_execs WHERE sandbox_id = ? AND op_key = ? AND caller_id = ?`,
		sandboxID, opKey, callerID))
	if err != nil {
		return sandbox.ExecRecord{}, sandbox.Sandbox{}, err
	}
	return e, sb, nil
}

func (s *Store) GetPendingUnconfirmedExec(ctx context.Context, sandboxID string) (sandbox.ExecRecord, bool, error) {
	e, err := scanSandboxExec(s.db.QueryRowContext(ctx,
		`SELECT `+sandboxExecColumns+` FROM sandbox_execs WHERE sandbox_id = ? AND dispatch_confirmed = 0 AND status IN (?, ?) LIMIT 1`,
		sandboxID, sandbox.ExecStatusStarting, sandbox.ExecStatusUnknown))
	if err != nil {
		if errors.Is(err, sandbox.ErrNotFound) {
			return sandbox.ExecRecord{}, false, nil
		}
		return sandbox.ExecRecord{}, false, err
	}
	return e, true, nil
}

func (s *Store) ListNonTerminalSandboxExecs(ctx context.Context, sandboxID string, limit int) ([]sandbox.ExecRecord, error) {
	if limit <= 0 {
		limit = 256
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+sandboxExecColumns+` FROM sandbox_execs
		 WHERE sandbox_id = ? AND status IN (?, ?, ?)
		 ORDER BY created_at ASC, exec_id ASC LIMIT ?`,
		sandboxID, sandbox.ExecStatusStarting, sandbox.ExecStatusRunning, sandbox.ExecStatusUnknown, limit)
	if err != nil {
		return nil, fmt.Errorf("list non-terminal sandbox execs: %w", err)
	}
	defer rows.Close()
	var out []sandbox.ExecRecord
	for rows.Next() {
		item, err := scanSandboxExec(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) RollbackStartingExec(ctx context.Context, sandboxID, execID string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM sandbox_execs WHERE sandbox_id = ? AND exec_id = ? AND status = ? AND dispatch_confirmed = 0`,
		sandboxID, execID, sandbox.ExecStatusStarting)
	if err != nil {
		return false, fmt.Errorf("rollback starting sandbox exec: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// clearSandboxWriteFenceIfCleanLocked clears sandboxes.write_fenced=0 on a ready sandbox
// ONLY when neither sandbox_uploads nor sandbox_execs has any remaining pending/fenced row.
func clearSandboxWriteFenceIfCleanLocked(ctx context.Context, q queryer, sandboxID, nowStr string) error {
	_, err := q.ExecContext(ctx, `UPDATE sandboxes SET write_fenced = 0, updated_at = ?
		WHERE id = ? AND state = ? AND write_fenced = 1
		  AND NOT EXISTS (SELECT 1 FROM sandbox_uploads WHERE sandbox_id = ? AND status IN (?, ?))
		  AND NOT EXISTS (SELECT 1 FROM sandbox_execs WHERE sandbox_id = ? AND dispatch_confirmed = 0 AND status IN (?, ?))`,
		nowStr, sandboxID, sandbox.StateReady,
		sandboxID, sandbox.UploadStatusStarting, sandbox.UploadStatusUnknown,
		sandboxID, sandbox.ExecStatusStarting, sandbox.ExecStatusUnknown)
	return err
}

// ApplyObservedExecState monotonically merges a verified daemon ExecState into SQLite
// on a non-terminal sandbox after enforcing exact (execId, opKey, requestFingerprint)
// triple identity match. Terminal rows are irreversible and log counters never regress.
func (s *Store) ApplyObservedExecState(ctx context.Context, sandboxID, execID string, state daemonv1.ExecState, clearFence bool, now time.Time) (out sandbox.ExecRecord, applied bool, err error) {
	nowStr := sandbox.FormatTimestamp(now.UTC().Truncate(time.Second))
	err = s.withImmediateTx(ctx, func(q queryer) error {
		var sbState string
		if sErr := q.QueryRowContext(ctx, `SELECT state FROM sandboxes WHERE id = ?`, sandboxID).Scan(&sbState); sErr != nil {
			if errors.Is(sErr, sql.ErrNoRows) {
				return sandbox.ErrNotFound
			}
			return fmt.Errorf("query parent sandbox state: %w", sErr)
		}
		rec, app, applyErr := applyObservedExecStateLocked(ctx, q, sandboxID, sbState, execID, state, clearFence, nowStr)
		if applyErr != nil {
			return applyErr
		}
		out = rec
		applied = app
		return nil
	})
	return out, applied, err
}

// ApplyObservedExecStatesBatch monotonically merges a batch of daemon ExecState records
// in a single short SQLite transaction, enforcing exact (execId, opKey, requestFingerprint)
// triple identity match on every matched row.
func (s *Store) ApplyObservedExecStatesBatch(ctx context.Context, sandboxID string, states []daemonv1.ExecState, clearFence bool, now time.Time) (appliedCount int, err error) {
	if len(states) == 0 {
		return 0, nil
	}
	nowStr := sandbox.FormatTimestamp(now.UTC().Truncate(time.Second))
	err = s.withImmediateTx(ctx, func(q queryer) error {
		var sbState string
		if sErr := q.QueryRowContext(ctx, `SELECT state FROM sandboxes WHERE id = ?`, sandboxID).Scan(&sbState); sErr != nil {
			if errors.Is(sErr, sql.ErrNoRows) {
				return sandbox.ErrNotFound
			}
			return fmt.Errorf("query parent sandbox state: %w", sErr)
		}
		if sandbox.IsTerminalState(sbState) {
			return nil
		}
		for _, state := range states {
			_, applied, applyErr := applyObservedExecStateLocked(ctx, q, sandboxID, sbState, state.ExecID, state, clearFence, nowStr)
			if errors.Is(applyErr, sandbox.ErrNotFound) {
				continue
			}
			if applyErr != nil {
				return applyErr
			}
			if applied {
				appliedCount++
			}
		}
		return nil
	})
	return appliedCount, err
}

func applyObservedExecStateLocked(ctx context.Context, q queryer, sandboxID, sbState, execID string, state daemonv1.ExecState, clearFence bool, nowStr string) (sandbox.ExecRecord, bool, error) {
	cur, lookupErr := scanSandboxExec(q.QueryRowContext(ctx,
		`SELECT `+sandboxExecColumns+` FROM sandbox_execs WHERE sandbox_id = ? AND exec_id = ?`,
		sandboxID, execID))
	if lookupErr != nil {
		return sandbox.ExecRecord{}, false, lookupErr
	}
	// Mandatory triple-identity binding: wrong execId, opKey, or requestFingerprint
	// MUST NEVER confirm dispatch, overwrite state, or clear write_fenced.
	if state.ExecID != cur.ExecID || state.OpKey != cur.OpKey || state.RequestFingerprint != cur.RequestFingerprint {
		return sandbox.ExecRecord{}, false, fmt.Errorf("%w: observed exec identity mismatch", sandbox.ErrRuntimeIdentityInvalid)
	}
	if sandbox.IsTerminalState(sbState) {
		return cur, false, nil
	}
	// A late observation cannot reopen an expired dispatch. Cleanup can still
	// record terminal evidence without clearing the fence.
	if clearFence && !cur.DispatchConfirmed && (sbState != sandbox.StateReady ||
		(cur.ConvergeDeadlineAt != "" && cur.ConvergeDeadlineAt <= nowStr)) {
		return sandbox.ExecRecord{}, false, sandbox.ErrInvalidState
	}

	// Terminal exec state is irreversible: never overwrite terminal facts with late receipts.
	if sandbox.IsTerminalExecStatus(cur.Status) {
		if !cur.DispatchConfirmed {
			if _, err := q.ExecContext(ctx,
				`UPDATE sandbox_execs SET dispatch_confirmed = 1, converge_deadline_at = NULL, updated_at = ? WHERE sandbox_id = ? AND exec_id = ?`,
				nowStr, sandboxID, execID); err != nil {
				return sandbox.ExecRecord{}, false, fmt.Errorf("confirm already-terminal exec: %w", err)
			}
			cur.DispatchConfirmed = true
			cur.ConvergeDeadlineAt = ""
		}
		if clearFence {
			if err := clearSandboxWriteFenceIfCleanLocked(ctx, q, sandboxID, nowStr); err != nil {
				return sandbox.ExecRecord{}, false, fmt.Errorf("clear sandbox write fence after terminal exec confirm: %w", err)
			}
		}
		return cur, false, nil
	}

	nextStatus := state.Status
	if !sandbox.IsTerminalExecStatus(nextStatus) {
		// Monotonic progression among non-terminal states: never regress running -> starting.
		if cur.Status == sandbox.ExecStatusRunning && nextStatus == sandbox.ExecStatusStarting {
			nextStatus = sandbox.ExecStatusRunning
		}
	}

	stdoutBytes := maxInt64(cur.StdoutBytes, state.StdoutBytes)
	stdoutRetained := maxInt64(cur.StdoutRetainedBytes, state.StdoutRetainedBytes)
	stdoutTrunc := cur.StdoutTruncated || state.StdoutTruncated
	stderrBytes := maxInt64(cur.StderrBytes, state.StderrBytes)
	stderrRetained := maxInt64(cur.StderrRetainedBytes, state.StderrRetainedBytes)
	stderrTrunc := cur.StderrTruncated || state.StderrTruncated

	startedAt := cur.StartedAt
	if startedAt == "" && state.StartedAt != nil {
		startedAt = *state.StartedAt
	}
	finishedAt := cur.FinishedAt
	if state.FinishedAt != nil && *state.FinishedAt != "" {
		finishedAt = *state.FinishedAt
	}
	termBy := cur.TerminatedBy
	if state.TerminatedBy != nil && *state.TerminatedBy != "" {
		termBy = *state.TerminatedBy
	}
	errCode := cur.ErrorCode
	if state.ErrorCode != nil && *state.ErrorCode != "" {
		errCode = *state.ErrorCode
	}
	exitCode := cur.ExitCode
	if state.ExitCode != nil {
		v := *state.ExitCode
		exitCode = &v
	}
	sig := cur.Signal
	if state.Signal != nil {
		v := *state.Signal
		sig = &v
	}
	reapClean := cur.ReapClean
	if state.ReapClean != nil {
		v := *state.ReapClean
		reapClean = &v
	}
	timedOut := cur.TimedOut || state.TimedOut

	res, err := q.ExecContext(ctx, `UPDATE sandbox_execs SET
		status = ?,
		source = ?,
		exit_code = ?,
		signal = ?,
		timed_out = ?,
		terminated_by = ?,
		stdout_bytes = ?,
		stdout_retained_bytes = ?,
		stdout_truncated = ?,
		stderr_bytes = ?,
		stderr_retained_bytes = ?,
		stderr_truncated = ?,
		reap_clean = ?,
		dispatch_confirmed = 1,
		converge_deadline_at = NULL,
		started_at = ?,
		finished_at = ?,
		error_code = ?,
		updated_at = ?
	 WHERE sandbox_id = ? AND exec_id = ? AND op_key = ? AND request_fingerprint = ? AND status IN (?, ?, ?)`,
		nextStatus,
		daemonv1.SourceSandbox,
		nullableIntPtr(exitCode),
		nullableIntPtr(sig),
		boolToInt(timedOut),
		nullableString(termBy),
		stdoutBytes,
		stdoutRetained,
		boolToInt(stdoutTrunc),
		stderrBytes,
		stderrRetained,
		boolToInt(stderrTrunc),
		nullableBoolPtr(reapClean),
		nullableString(startedAt),
		nullableString(finishedAt),
		nullableString(errCode),
		nowStr,
		sandboxID, execID, cur.OpKey, cur.RequestFingerprint,
		sandbox.ExecStatusStarting, sandbox.ExecStatusRunning, sandbox.ExecStatusUnknown)
	if err != nil {
		return sandbox.ExecRecord{}, false, fmt.Errorf("apply observed sandbox exec state: %w", err)
	}
	applied := false
	if n, _ := res.RowsAffected(); n == 1 {
		applied = true
	}
	if clearFence {
		if err := clearSandboxWriteFenceIfCleanLocked(ctx, q, sandboxID, nowStr); err != nil {
			return sandbox.ExecRecord{}, false, fmt.Errorf("clear sandbox write fence after exec sync: %w", err)
		}
	}
	updated, rErr := scanSandboxExec(q.QueryRowContext(ctx,
		`SELECT `+sandboxExecColumns+` FROM sandbox_execs WHERE sandbox_id = ? AND exec_id = ?`,
		sandboxID, execID))
	if rErr != nil {
		return sandbox.ExecRecord{}, false, rErr
	}
	return updated, applied, nil
}

// MarkExecNotStarted atomically transitions an unconfirmed starting/unknown exec
// to terminal not_started (used for EXEC_CWD_MISSING or verified fence-absent).
func (s *Store) MarkExecNotStarted(ctx context.Context, sandboxID, execID, errorCode string, clearFence bool, now time.Time) (out sandbox.ExecRecord, applied bool, err error) {
	nowStr := sandbox.FormatTimestamp(now.UTC().Truncate(time.Second))
	err = s.withImmediateTx(ctx, func(q queryer) error {
		res, err := q.ExecContext(ctx, `UPDATE sandbox_execs SET
			status = ?,
			reap_clean = 1,
			dispatch_confirmed = 1,
			converge_deadline_at = NULL,
			finished_at = COALESCE(finished_at, ?),
			error_code = ?,
			updated_at = ?
		 WHERE sandbox_id = ? AND exec_id = ? AND dispatch_confirmed = 0 AND status IN (?, ?)
		   AND EXISTS (SELECT 1 FROM sandboxes s WHERE s.id = sandbox_execs.sandbox_id AND s.state NOT IN (?, ?))`,
			sandbox.ExecStatusNotStarted,
			nowStr,
			nullableString(errorCode),
			nowStr,
			sandboxID, execID,
			sandbox.ExecStatusStarting, sandbox.ExecStatusUnknown,
			sandbox.StateTerminated, sandbox.StateCancelled)
		if err != nil {
			return fmt.Errorf("mark sandbox exec not_started: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			applied = true
			if clearFence {
				if err := clearSandboxWriteFenceIfCleanLocked(ctx, q, sandboxID, nowStr); err != nil {
					return fmt.Errorf("clear sandbox write fence after exec not_started: %w", err)
				}
			}
		}
		cur, rErr := scanSandboxExec(q.QueryRowContext(ctx,
			`SELECT `+sandboxExecColumns+` FROM sandbox_execs WHERE sandbox_id = ? AND exec_id = ?`,
			sandboxID, execID))
		if rErr != nil {
			return rErr
		}
		out = cur
		return nil
	})
	return out, applied, err
}

// MarkExecUnknownAndFence atomically transitions an unconfirmed starting exec
// to unknown, computes converge_deadline_at = min(now+30s, sandbox.deadline_at),
// and sets sandboxes.write_fenced = 1.
func (s *Store) MarkExecUnknownAndFence(ctx context.Context, sandboxID, execID string, now time.Time) (applied bool, err error) {
	nowUTC := now.UTC().Truncate(time.Second)
	nowStr := sandbox.FormatTimestamp(nowUTC)
	convergeStr := sandbox.FormatTimestamp(nowUTC.Add(sandbox.DefaultExecConvergeGrace))
	err = s.withImmediateTx(ctx, func(q queryer) error {
		res, err := q.ExecContext(ctx, `UPDATE sandbox_execs SET
			status = ?,
			converge_deadline_at = COALESCE(
				converge_deadline_at,
				(SELECT CASE
					WHEN s.deadline_at IS NOT NULL AND s.deadline_at < ? THEN s.deadline_at
					ELSE ?
				 END FROM sandboxes s WHERE s.id = sandbox_execs.sandbox_id)
			),
			updated_at = ?
		 WHERE sandbox_id = ? AND exec_id = ? AND dispatch_confirmed = 0 AND status = ?
		   AND EXISTS (SELECT 1 FROM sandboxes s WHERE s.id = sandbox_execs.sandbox_id AND s.state NOT IN (?, ?))`,
			sandbox.ExecStatusUnknown, convergeStr, convergeStr, nowStr,
			sandboxID, execID, sandbox.ExecStatusStarting,
			sandbox.StateTerminated, sandbox.StateCancelled)
		if err != nil {
			return fmt.Errorf("mark sandbox exec unknown: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return nil
		}
		applied = true
		if _, err := q.ExecContext(ctx,
			`UPDATE sandboxes SET write_fenced = 1, updated_at = CASE WHEN state = ? THEN ? ELSE updated_at END
			 WHERE id = ? AND state IN (?, ?)`,
			sandbox.StateReady, nowStr, sandboxID, sandbox.StateReady, sandbox.StateTerminating); err != nil {
			return fmt.Errorf("fence sandbox for unknown exec: %w", err)
		}
		return nil
	})
	return applied, err
}

// ExpirePendingExecAndTerminate atomically verifies exact execID is still an
// unconfirmed pending row on a ready sandbox, promotes starting->unknown if needed,
// keeps write_fenced=1, and transitions sandboxes ready -> terminating.
func (s *Store) ExpirePendingExecAndTerminate(ctx context.Context, sandboxID, execID, reason string, now time.Time) (applied bool, err error) {
	nowStr := sandbox.FormatTimestamp(now.UTC().Truncate(time.Second))
	err = s.withImmediateTx(ctx, func(q queryer) error {
		var curStatus string
		if qErr := q.QueryRowContext(ctx,
			`SELECT status FROM sandbox_execs
			 WHERE sandbox_id = ? AND exec_id = ? AND dispatch_confirmed = 0 AND status IN (?, ?)`,
			sandboxID, execID, sandbox.ExecStatusStarting, sandbox.ExecStatusUnknown).Scan(&curStatus); qErr != nil {
			if errors.Is(qErr, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("check pending exec before expiration: %w", qErr)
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
			return fmt.Errorf("transition ready sandbox terminating on exec expiry: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return nil
		}
		if curStatus == sandbox.ExecStatusStarting {
			if _, err := q.ExecContext(ctx,
				`UPDATE sandbox_execs SET status = ?, updated_at = ?
				 WHERE sandbox_id = ? AND exec_id = ? AND dispatch_confirmed = 0 AND status = ?`,
				sandbox.ExecStatusUnknown, nowStr, sandboxID, execID, sandbox.ExecStatusStarting); err != nil {
				return fmt.Errorf("promote expired starting exec to unknown: %w", err)
			}
		}
		applied = true
		return nil
	})
	return applied, err
}

// finalizeSandboxExecsOnTerminationLocked is the single shared closure SQL used
// both on Pod loss/cleanup and inside FinalizeSandboxTerminated. It never overwrites
// already-known terminal exec statuses.
func finalizeSandboxExecsOnTerminationLocked(ctx context.Context, q queryer, sandboxID string, includeUnknown bool, nowStr string) error {
	if includeUnknown {
		if _, err := q.ExecContext(ctx, `UPDATE sandbox_execs SET
			status = ?,
			finished_at = COALESCE(finished_at, ?),
			updated_at = ?
		 WHERE sandbox_id = ? AND status IN (?, ?, ?)`,
			sandbox.ExecStatusLost, nowStr, nowStr,
			sandboxID, sandbox.ExecStatusStarting, sandbox.ExecStatusRunning, sandbox.ExecStatusUnknown); err != nil {
			return fmt.Errorf("mark sandbox execs lost: %w", err)
		}
		return nil
	}
	if _, err := q.ExecContext(ctx, `UPDATE sandbox_execs SET
		status = ?,
		finished_at = COALESCE(finished_at, ?),
		updated_at = ?
	 WHERE sandbox_id = ? AND dispatch_confirmed = 1 AND status IN (?, ?)`,
		sandbox.ExecStatusLost, nowStr, nowStr,
		sandboxID, sandbox.ExecStatusStarting, sandbox.ExecStatusRunning); err != nil {
		return fmt.Errorf("mark confirmed sandbox execs lost: %w", err)
	}
	if _, err := q.ExecContext(ctx, `UPDATE sandbox_execs SET
		status = ?,
		updated_at = ?
	 WHERE sandbox_id = ? AND dispatch_confirmed = 0 AND status = ?`,
		sandbox.ExecStatusUnknown, nowStr,
		sandboxID, sandbox.ExecStatusStarting); err != nil {
		return fmt.Errorf("mark unconfirmed starting sandbox execs unknown: %w", err)
	}
	return nil
}

// MarkSandboxExecsLostOnPodLoss transitions non-terminal execs on confirmed Pod loss/exit
// without ever overwriting already-known terminal statuses.
func (s *Store) MarkSandboxExecsLostOnPodLoss(ctx context.Context, sandboxID string, includeUnknown bool, now time.Time) error {
	nowStr := sandbox.FormatTimestamp(now.UTC().Truncate(time.Second))
	return s.withImmediateTx(ctx, func(q queryer) error {
		return finalizeSandboxExecsOnTerminationLocked(ctx, q, sandboxID, includeUnknown, nowStr)
	})
}

func maxInt64(a, b int64) int64 {
	if b > a {
		return b
	}
	return a
}
