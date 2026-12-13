package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	execution "github.com/lorelum/agent-platform/internal/controlplane/execution"
	apperr "github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"time"
)

// execution 与产物可用性的取值；终止事实（Termination）一经写入不再改写。

// FormatTime 是 execution 时间戳的唯一格式（定宽 UTC，字典序即时间序，保留期比较依赖它）。

const executionColumns = `id, caller_id, idempotency_key, request_hash, environment_name, environment_image, runtime_image,
 protocols, models, max_requests, max_concurrent, input_sha256, input_bytes, input_present, reserved_artifact_bytes,
 state, created_at, terminated_at, term_source, term_reason, exit_code, term_signal, oom_killed,
 artifact_state, artifact_reason, artifact_bytes, artifact_sha256, cancel_requested_at, call_snapshot, dependencies, cp_image, creation_started, token_sha256, gateway_instance, pod_uid, secret_uid, resources_cleaned`

func scanExecution(row interface{ Scan(...any) error }) (execution.Execution, error) {
	var e execution.Execution
	var protocols, models, call, deps string
	var terminatedAt, source, reason, signal sql.NullString
	var exitCode sql.NullInt64
	var oom bool
	if err := row.Scan(&e.ID, &e.CallerID, &e.IdempotencyKey, &e.RequestHash, &e.EnvironmentName, &e.EnvironmentImage, &e.RuntimeImage,
		&protocols, &models, &e.MaxRequests, &e.MaxConcurrent, &e.InputSHA256, &e.InputBytes, &e.InputPresent, &e.ReservedArtifact,
		&e.State, &e.CreatedAt, &terminatedAt, &source, &reason, &exitCode, &signal, &oom,
		&e.Artifact.State, &e.Artifact.Reason, &e.Artifact.Bytes, &e.Artifact.SHA256, &e.CancelRequestedAt, &call, &deps, &e.CPImage, &e.CreationStarted, &e.TokenSHA256, &e.GatewayInstance, &e.PodUID, &e.SecretUID, &e.ResourcesCleaned); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return e, fmt.Errorf("execution: %w", apperr.ErrNotFound)
		}
		return e, fmt.Errorf("scan execution: %w", err)
	}
	if err := json.Unmarshal([]byte(protocols), &e.Protocols); err != nil {
		return e, fmt.Errorf("read execution protocols: %w", err)
	}
	if err := json.Unmarshal([]byte(models), &e.Models); err != nil {
		return e, fmt.Errorf("read execution models: %w", err)
	}
	if err := json.Unmarshal([]byte(call), &e.Call); err != nil {
		return e, fmt.Errorf("read execution call: %w", err)
	}
	if err := json.Unmarshal([]byte(deps), &e.Dependencies); err != nil {
		return e, fmt.Errorf("read execution dependencies: %w", err)
	}
	if terminatedAt.Valid {
		t := &execution.Termination{At: terminatedAt.String, Source: source.String, Reason: reason.String, Signal: signal.String, OOM: oom}
		if exitCode.Valid {
			code := int(exitCode.Int64)
			t.ExitCode = &code
		}
		e.Termination = t
	}
	return e, nil
}

// errImmediateBusy is set only before any admission reads or writes. Commit
// failures must never be classified as a safe-to-retry reservation failure.
var errImmediateBusy = errors.New("sqlite write reservation unavailable")

// withImmediateTx reserves the writer before reading. Only BEGIN is retried;
// validation, writes and COMMIT run once on the same connection.
func (s *Store) withImmediateTx(ctx context.Context, fn func(q queryer) error) (err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: %w", errImmediateBusy, ctx.Err())
		}
		return fmt.Errorf("acquire connection: %w", err)
	}
	var busyTimeout int
	active, changedTimeout, discard := false, false, false
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if active && !discard {
			if _, rollbackErr := conn.ExecContext(cleanup, "ROLLBACK"); rollbackErr != nil {
				err = errors.Join(err, fmt.Errorf("rollback immediate transaction: %w", rollbackErr))
				discard = true
			}
		}
		if changedTimeout && !discard {
			if _, restoreErr := conn.ExecContext(cleanup, fmt.Sprintf("PRAGMA busy_timeout=%d", busyTimeout)); restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("restore busy timeout: %w", restoreErr))
				discard = true
			}
		}
		if discard {
			// Raw's ErrBadConn removes the physical connection from the pool;
			// Close alone would return a possibly active transaction to it.
			if dropErr := conn.Raw(func(any) error { return driver.ErrBadConn }); dropErr != nil && !errors.Is(dropErr, driver.ErrBadConn) && !errors.Is(dropErr, sql.ErrConnDone) {
				err = errors.Join(err, fmt.Errorf("discard transaction connection: %w", dropErr))
			}
		}
		if closeErr := conn.Close(); closeErr != nil && !errors.Is(closeErr, sql.ErrConnDone) {
			err = errors.Join(err, fmt.Errorf("close transaction connection: %w", closeErr))
		}
	}()
	if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: %w", errImmediateBusy, ctx.Err())
		}
		return fmt.Errorf("read busy timeout: %w", err)
	}
	// SQLite's default busy handler does not promptly observe cancellation.
	// Keep its existing wait budget, but wait in Go before the transaction starts.
	changedTimeout = true
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: %w", errImmediateBusy, ctx.Err())
		}
		return fmt.Errorf("disable connection busy handler: %w", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, time.Duration(busyTimeout)*time.Millisecond)
	defer cancel()
	var tick *time.Ticker
	defer func() {
		if tick != nil {
			tick.Stop()
		}
	}()
	for {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: %w", errImmediateBusy, ctx.Err())
		}
		if tick != nil && waitCtx.Err() != nil {
			return fmt.Errorf("%w: %w", errImmediateBusy, waitCtx.Err())
		}
		_, beginErr := conn.ExecContext(ctx, "BEGIN IMMEDIATE")
		if beginErr == nil {
			active = true
			if busyTimeout > 0 && waitCtx.Err() != nil {
				return fmt.Errorf("%w: %w", errImmediateBusy, waitCtx.Err())
			}
			break
		}
		var coded interface{ Code() int }
		if !errors.As(beginErr, &coded) || coded.Code() != 5 {
			// A canceled Exec can have executed BEGIN before reporting its
			// context error. Never return that connection to the pool.
			discard = true
			if ctx.Err() != nil {
				return fmt.Errorf("%w: %w", errImmediateBusy, ctx.Err())
			}
			return fmt.Errorf("begin immediate: %w", beginErr)
		}
		if tick == nil {
			tick = time.NewTicker(10 * time.Millisecond)
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("%w: %w", errImmediateBusy, waitCtx.Err())
		case <-tick.C:
		}
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout=%d", busyTimeout)); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: %w", errImmediateBusy, ctx.Err())
		}
		return fmt.Errorf("restore transaction busy timeout: %w", err)
	}
	changedTimeout = false
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", errImmediateBusy, err)
	}
	if err := fn(conn); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit immediate transaction (result unconfirmed): %w", err)
	}
	active = false
	return nil
}

// ExecutionAccounting 返回非终态 execution 数与已占用字节：已落盘的输入、可用产物，
// 加上尚未得出收集结论的 execution 的产物预留。唯一口径，重启后由 DB 重建。
func (s *Store) ExecutionAccounting(ctx context.Context) (active int, usedBytes int64, err error) {
	return executionAccounting(ctx, s.db)
}

// CheckExecutionAdmission 是写盘前的非权威预检：extra 为本次输入与产物预留。
// 权威检查仍在 AcceptExecution 的写事务内；预检让常见的拒绝不产生任何落盘字节。
func (s *Store) CheckExecutionAdmission(ctx context.Context, extra int64, adm execution.ExecutionAdmission) error {
	active, used, err := executionAccounting(ctx, s.db)
	if err != nil {
		return err
	}
	return execution.CheckAdmission(active, used, extra, adm)
}

// ExecutionFileRefs 返回 DB 是否仍引用该 execution 的输入文件与产物文件；无记录则都为 false。
func (s *Store) ExecutionFileRefs(ctx context.Context, id string) (input, artifact bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT input_present = 1, artifact_state = '`+execution.ArtifactAvailable+`' FROM executions WHERE id = ?`, id).Scan(&input, &artifact)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	return input, artifact, err
}

// FinalizeUncollectedArtifacts 在产物期限结束时结束仍无收集结论的终止记录：标为不可用并释放预留。
// 单条条件更新，与迟到的 SetExecutionArtifact 互斥（谁先到谁生效），不会留下已记可用却被删的文件。
func (s *Store) FinalizeUncollectedArtifacts(ctx context.Context, cutoff string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE executions SET artifact_reason = 'collection_timeout'
WHERE state = '`+execution.ExecutionTerminated+`' AND terminated_at < ? AND artifact_state = '`+execution.ArtifactUnavailable+`' AND artifact_reason = '`+execution.ArtifactNotCollected+`'`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("finalize uncollected artifacts: %w", err)
	}
	return res.RowsAffected()
}

func executionAccounting(ctx context.Context, q queryer) (active int, usedBytes int64, err error) {
	err = q.QueryRowContext(ctx, `SELECT
  COALESCE(SUM(CASE WHEN state != '`+execution.ExecutionTerminated+`' THEN 1 ELSE 0 END), 0),
  COALESCE(SUM(
    CASE WHEN input_present = 1 THEN input_bytes ELSE 0 END
  + CASE WHEN artifact_state = '`+execution.ArtifactAvailable+`' THEN artifact_bytes ELSE 0 END
  + CASE WHEN state != '`+execution.ExecutionTerminated+`' OR (artifact_state = '`+execution.ArtifactUnavailable+`' AND artifact_reason = '`+execution.ArtifactNotCollected+`') THEN reserved_artifact_bytes ELSE 0 END), 0)
FROM executions`).Scan(&active, &usedBytes)
	if err != nil {
		return 0, 0, fmt.Errorf("execution accounting: %w", err)
	}
	return active, usedBytes, nil
}

// AcceptExecution 在一个写事务内完成：幂等查找（调用方 ID + 键）、并发与容量检查、插入。
// 同键同内容返回已有记录（created=false）；同键不同内容返回 ErrIdempotencyConflict。
func (s *Store) AcceptExecution(ctx context.Context, e execution.Execution, adm execution.ExecutionAdmission) (stored execution.Execution, created bool, err error) {
	protocols, err := json.Marshal(e.Protocols)
	if err != nil {
		return execution.Execution{}, false, fmt.Errorf("encode protocols: %w", err)
	}
	models, err := json.Marshal(e.Models)
	if err != nil {
		return execution.Execution{}, false, fmt.Errorf("encode models: %w", err)
	}
	call, err := json.Marshal(e.Call)
	if err != nil {
		return execution.Execution{}, false, err
	}
	deps, err := json.Marshal(e.Dependencies)
	if err != nil {
		return execution.Execution{}, false, err
	}
	err = s.withImmediateTx(ctx, func(q queryer) error {
		existing, err := scanExecution(q.QueryRowContext(ctx, `SELECT `+executionColumns+` FROM executions WHERE caller_id = ? AND idempotency_key = ?`, e.CallerID, e.IdempotencyKey))
		switch {
		case err == nil:
			if existing.RequestHash != e.RequestHash {
				return execution.ErrIdempotencyConflict
			}
			stored = existing
			return nil
		case !errors.Is(err, apperr.ErrNotFound):
			return err
		}
		active, used, err := executionAccounting(ctx, q)
		if err != nil {
			return err
		}
		if err := execution.CheckAdmission(active, used, e.InputBytes+e.ReservedArtifact, adm); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `INSERT INTO executions
 (id, caller_id, idempotency_key, request_hash, environment_name, environment_image, runtime_image, protocols, models,
  max_requests, max_concurrent, input_sha256, input_bytes, reserved_artifact_bytes, created_at, call_snapshot, dependencies, cp_image)
 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			e.ID, e.CallerID, e.IdempotencyKey, e.RequestHash, e.EnvironmentName, e.EnvironmentImage, e.RuntimeImage, string(protocols), string(models),
			e.MaxRequests, e.MaxConcurrent, e.InputSHA256, e.InputBytes, e.ReservedArtifact, e.CreatedAt, string(call), string(deps), e.CPImage); err != nil {
			return fmt.Errorf("insert execution: %w", err)
		}
		stored, created = e, true
		stored.InputPresent, stored.State = true, execution.ExecutionAccepted
		stored.Artifact = execution.ArtifactStatus{State: execution.ArtifactUnavailable, Reason: execution.ArtifactNotCollected}
		return nil
	})
	if err != nil {
		return execution.Execution{}, false, err
	}
	return stored, created, nil
}

// FindExecutionByKey 按（调用方 ID，幂等键）查找；不存在返回 ErrNotFound。
func (s *Store) FindExecutionByKey(ctx context.Context, callerID, key string) (execution.Execution, error) {
	return scanExecution(s.db.QueryRowContext(ctx, `SELECT `+executionColumns+` FROM executions WHERE caller_id = ? AND idempotency_key = ?`, callerID, key))
}

// GetExecution 只返回属于该调用方的记录。
func (s *Store) GetExecution(ctx context.Context, callerID, id string) (execution.Execution, error) {
	return scanExecution(s.db.QueryRowContext(ctx, `SELECT `+executionColumns+` FROM executions WHERE caller_id = ? AND id = ?`, callerID, id))
}

func (s *Store) ExecutionByID(ctx context.Context, id string) (execution.Execution, error) {
	return scanExecution(s.db.QueryRowContext(ctx, `SELECT `+executionColumns+` FROM executions WHERE id = ?`, id))
}

// MarkExecutionRunning 把已受理推进为运行中；其他状态返回 ErrConflict。
func (s *Store) MarkExecutionRunning(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE executions SET state = '`+execution.ExecutionRunning+`' WHERE id = ? AND state = '`+execution.ExecutionAccepted+`'`, id)
	if err != nil {
		return fmt.Errorf("mark execution running: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	if _, err := s.ExecutionByID(ctx, id); err != nil {
		return err
	}
	return fmt.Errorf("execution %s is not accepted: %w", id, apperr.ErrConflict)
}

// TerminateExecution 写入终止事实。条件更新保证只有第一个写者生效：完成与取消竞态、
// 重复取消、对已终止记录的写入都返回现有记录且 applied=false，不改写。
// artifactReason 非空时，若收集尚无结论则同时把产物标为不可用（原因即该值）。
func (s *Store) TerminateExecution(ctx context.Context, id string, t execution.Termination, artifactReason string) (e execution.Execution, applied bool, err error) {
	var exitCode any
	if t.ExitCode != nil {
		exitCode = *t.ExitCode
	}
	res, err := s.db.ExecContext(ctx, `UPDATE executions SET
  state = '`+execution.ExecutionTerminated+`', terminated_at = ?, term_source = ?, term_reason = ?, exit_code = ?, term_signal = NULLIF(?, ''), oom_killed = ?,
  artifact_reason = CASE WHEN ? != '' AND artifact_state = '`+execution.ArtifactUnavailable+`' AND artifact_reason = '`+execution.ArtifactNotCollected+`' THEN ? ELSE artifact_reason END
WHERE id = ? AND state != '`+execution.ExecutionTerminated+`'`,
		t.At, t.Source, t.Reason, exitCode, t.Signal, t.OOM, artifactReason, artifactReason, id)
	if err != nil {
		return execution.Execution{}, false, fmt.Errorf("terminate execution: %w", err)
	}
	n, _ := res.RowsAffected()
	e, err = s.ExecutionByID(ctx, id)
	return e, n == 1, err
}

// SetExecutionArtifact 记录产物已可用；仅在收集尚无结论时生效，否则 ErrConflict。
func (s *Store) SetExecutionArtifact(ctx context.Context, id string, bytes int64, sha256 string) error {
	return s.setArtifact(ctx, id, `UPDATE executions SET artifact_state = '`+execution.ArtifactAvailable+`', artifact_reason = '', artifact_bytes = ?, artifact_sha256 = ?
WHERE id = ? AND artifact_state = '`+execution.ArtifactUnavailable+`' AND artifact_reason = '`+execution.ArtifactNotCollected+`'`, bytes, sha256, id)
}

// FailExecutionArtifact 记录收集已无产物可交付及原因；仅在收集尚无结论时生效，否则 ErrConflict。
func (s *Store) FailExecutionArtifact(ctx context.Context, id, reason string) error {
	return s.setArtifact(ctx, id, `UPDATE executions SET artifact_reason = ?
WHERE id = ? AND artifact_state = '`+execution.ArtifactUnavailable+`' AND artifact_reason = '`+execution.ArtifactNotCollected+`'`, reason, id)
}

func (s *Store) setArtifact(ctx context.Context, id, query string, args ...any) error {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("update execution artifact: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	if _, err := s.ExecutionByID(ctx, id); err != nil {
		return err
	}
	return fmt.Errorf("execution %s artifact outcome already recorded: %w", id, apperr.ErrConflict)
}

// ExecutionFiles 标出某条已过产物期限的记录仍持有的文件。

// ListExecutionsPastArtifactRetention 返回终止早于 cutoff 且仍持有文件的记录。
func (s *Store) ListExecutionsPastArtifactRetention(ctx context.Context, cutoff string) ([]execution.ExecutionFiles, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, input_present, artifact_state = '`+execution.ArtifactAvailable+`' FROM executions
WHERE state = '`+execution.ExecutionTerminated+`' AND terminated_at < ? AND (input_present = 1 OR artifact_state = '`+execution.ArtifactAvailable+`') ORDER BY terminated_at`, cutoff)
	if err != nil {
		return nil, fmt.Errorf("list expired execution files: %w", err)
	}
	defer rows.Close()
	var out []execution.ExecutionFiles
	for rows.Next() {
		var f execution.ExecutionFiles
		if err := rows.Scan(&f.ID, &f.InputPresent, &f.ArtifactAvailable); err != nil {
			return nil, fmt.Errorf("scan expired execution files: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// MarkExecutionFilesRemoved 在文件已删除后释放其记账：输入标为不存在，可用产物转为已过期。
func (s *Store) MarkExecutionFilesRemoved(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE executions SET input_present = 0,
  artifact_state = CASE WHEN artifact_state = '`+execution.ArtifactAvailable+`' THEN '`+execution.ArtifactExpired+`' ELSE artifact_state END,
  artifact_reason = CASE WHEN artifact_state = '`+execution.ArtifactAvailable+`' THEN 'retention_elapsed' ELSE artifact_reason END,
  artifact_bytes = CASE WHEN artifact_state = '`+execution.ArtifactAvailable+`' THEN 0 ELSE artifact_bytes END
WHERE id = ? AND state = '`+execution.ExecutionTerminated+`'`, id)
	if err != nil {
		return fmt.Errorf("mark execution files removed: %w", err)
	}
	return nil
}

// DeleteExecutionsPastRecordRetention 删除终止早于 cutoff 且已不持有文件的记录；幂等键随记录一并失效。
func (s *Store) DeleteExecutionsPastRecordRetention(ctx context.Context, cutoff string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM executions
WHERE state = '`+execution.ExecutionTerminated+`' AND terminated_at < ? AND input_present = 0 AND artifact_state != '`+execution.ArtifactAvailable+`' AND (creation_started = 0 OR resources_cleaned = 1)`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("delete expired executions: %w", err)
	}
	return res.RowsAffected()
}

// RequestExecutionCancel records the first intent without changing termination or admission accounting.
func (s *Store) RequestExecutionCancel(ctx context.Context, callerID, id, at string) (execution.Execution, error) {
	if _, err := s.db.ExecContext(ctx, `UPDATE executions SET cancel_requested_at = ? WHERE caller_id = ? AND id = ? AND state != '`+execution.ExecutionTerminated+`' AND cancel_requested_at = ''`, at, callerID, id); err != nil {
		return execution.Execution{}, fmt.Errorf("request execution cancellation: %w", err)
	}
	return s.GetExecution(ctx, callerID, id)
}

func (s *Store) ListExecutionWork(ctx context.Context) ([]execution.Execution, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+executionColumns+` FROM executions WHERE resources_cleaned = 0 ORDER BY created_at`)
	if err != nil {
		return nil, fmt.Errorf("list execution work: %w", err)
	}
	defer rows.Close()
	var out []execution.Execution
	for rows.Next() {
		e, err := scanExecution(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
func (s *Store) BeginExecutionCreation(ctx context.Context, id, hash, instance string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE executions SET creation_started = 1, token_sha256 = ?, gateway_instance = ? WHERE id = ? AND creation_started = 0 AND state = '`+execution.ExecutionAccepted+`' AND cancel_requested_at = ''`, hash, instance, id)
	if err != nil {
		return fmt.Errorf("begin execution creation: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return apperr.ErrConflict
	}
	return nil
}
func (s *Store) SetExecutionResourceUIDs(ctx context.Context, id, pod, secret string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE executions SET pod_uid = CASE WHEN pod_uid = '' THEN ? ELSE pod_uid END, secret_uid = CASE WHEN secret_uid = '' THEN ? ELSE secret_uid END WHERE id = ?`, pod, secret, id)
	if err != nil {
		return fmt.Errorf("save execution resource identity: %w", err)
	}
	return nil
}
func (s *Store) SetExecutionResourcesCleaned(ctx context.Context, id string, cleaned bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE executions SET resources_cleaned = ? WHERE id = ? AND state = '`+execution.ExecutionTerminated+`'`, cleaned, id)
	if err != nil {
		return fmt.Errorf("mark execution cleanup: %w", err)
	}
	return nil
}
