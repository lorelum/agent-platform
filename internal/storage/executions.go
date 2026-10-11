package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// execution 与产物可用性的取值；终止事实（Termination）一经写入不再改写。
const (
	ExecutionAccepted   = "accepted"
	ExecutionRunning    = "running"
	ExecutionTerminated = "terminated"

	ArtifactAvailable   = "available"
	ArtifactUnavailable = "unavailable"
	ArtifactExpired     = "expired"

	// ArtifactNotCollected 是尚未得出收集结论时的 reason；它同时决定产物预留何时释放。
	ArtifactNotCollected = "not_collected"
)

var (
	// ErrIdempotencyConflict 同一调用方的幂等键已绑定不同内容。
	ErrIdempotencyConflict = errors.New("storage: idempotency key reused with different request")
	// ErrConcurrencyFull 非终态 execution 数已达上限。
	ErrConcurrencyFull = errors.New("storage: execution concurrency limit reached")
	// ErrStorageFull 已存数据加预留超出产物存储容量。
	ErrStorageFull = errors.New("storage: execution storage capacity exceeded")
)

type Termination struct {
	At       string `json:"at"`
	Source   string `json:"source"` // kubelet | wrapper | cp
	Reason   string `json:"reason"`
	ExitCode *int   `json:"exitCode,omitempty"`
	Signal   string `json:"signal,omitempty"`
	OOM      bool   `json:"oomKilled"`
}

type ArtifactStatus struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	Bytes  int64  `json:"bytes,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

type ExecutionCall struct {
	Protocol       string   `json:"protocol"`
	Model          string   `json:"model"`
	PromptFile     string   `json:"promptFile"`
	TimeoutSeconds int      `json:"timeoutSeconds"`
	PiArgs         []string `json:"piArgs,omitempty"`
}

type Execution struct {
	ID                                              string
	CallerID                                        string
	IdempotencyKey                                  string
	RequestHash                                     string
	EnvironmentName                                 string
	EnvironmentImage                                string
	RuntimeImage                                    string
	Protocols                                       []string
	Models                                          []string
	MaxRequests                                     int
	MaxConcurrent                                   int
	InputSHA256                                     string
	InputBytes                                      int64
	InputPresent                                    bool
	ReservedArtifact                                int64
	State                                           string
	CreatedAt                                       string
	Call                                            ExecutionCall
	Dependencies                                    []DependencyMapping
	CPImage                                         string
	CreationStarted                                 bool
	TokenSHA256, GatewayInstance, PodUID, SecretUID string
	ResourcesCleaned                                bool
	CancelRequestedAt                               string
	Termination                                     *Termination
	Artifact                                        ArtifactStatus
}

// ExecutionAdmission 是受理时的固定限额：并发 execution 数与存储容量。
type ExecutionAdmission struct {
	MaxActive     int
	CapacityBytes int64
}

// FormatTime 是 execution 时间戳的唯一格式（定宽 UTC，字典序即时间序，保留期比较依赖它）。
func FormatTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

const executionColumns = `id, caller_id, idempotency_key, request_hash, environment_name, environment_image, runtime_image,
 protocols, models, max_requests, max_concurrent, input_sha256, input_bytes, input_present, reserved_artifact_bytes,
 state, created_at, terminated_at, term_source, term_reason, exit_code, term_signal, oom_killed,
 artifact_state, artifact_reason, artifact_bytes, artifact_sha256, cancel_requested_at, call_snapshot, dependencies, cp_image, creation_started, token_sha256, gateway_instance, pod_uid, secret_uid, resources_cleaned`

func scanExecution(row interface{ Scan(...any) error }) (Execution, error) {
	var e Execution
	var protocols, models, call, deps string
	var terminatedAt, source, reason, signal sql.NullString
	var exitCode sql.NullInt64
	var oom bool
	if err := row.Scan(&e.ID, &e.CallerID, &e.IdempotencyKey, &e.RequestHash, &e.EnvironmentName, &e.EnvironmentImage, &e.RuntimeImage,
		&protocols, &models, &e.MaxRequests, &e.MaxConcurrent, &e.InputSHA256, &e.InputBytes, &e.InputPresent, &e.ReservedArtifact,
		&e.State, &e.CreatedAt, &terminatedAt, &source, &reason, &exitCode, &signal, &oom,
		&e.Artifact.State, &e.Artifact.Reason, &e.Artifact.Bytes, &e.Artifact.SHA256, &e.CancelRequestedAt, &call, &deps, &e.CPImage, &e.CreationStarted, &e.TokenSHA256, &e.GatewayInstance, &e.PodUID, &e.SecretUID, &e.ResourcesCleaned); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return e, fmt.Errorf("execution: %w", ErrNotFound)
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
		t := &Termination{At: terminatedAt.String, Source: source.String, Reason: reason.String, Signal: signal.String, OOM: oom}
		if exitCode.Valid {
			code := int(exitCode.Int64)
			t.ExitCode = &code
		}
		e.Termination = t
	}
	return e, nil
}

// withImmediateTx 以 BEGIN IMMEDIATE 取写锁后再读：容量与并发检查和插入之间不会插入别的写者
// （延迟事务读后升级写锁，并发下会以 SQLITE_BUSY_SNAPSHOT 失败而不是等待）。
func (s *Store) withImmediateTx(ctx context.Context, fn func(q queryer) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("begin immediate: %w", err)
	}
	if err := fn(conn); err != nil {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// ExecutionAccounting 返回非终态 execution 数与已占用字节：已落盘的输入、可用产物，
// 加上尚未得出收集结论的 execution 的产物预留。唯一口径，重启后由 DB 重建。
func (s *Store) ExecutionAccounting(ctx context.Context) (active int, usedBytes int64, err error) {
	return executionAccounting(ctx, s.db)
}

func checkAdmission(active int, used, extra int64, adm ExecutionAdmission) error {
	if active >= adm.MaxActive {
		return fmt.Errorf("%d active executions: %w", active, ErrConcurrencyFull)
	}
	if used+extra > adm.CapacityBytes {
		return fmt.Errorf("%d bytes in use: %w", used, ErrStorageFull)
	}
	return nil
}

// CheckExecutionAdmission 是写盘前的非权威预检：extra 为本次输入与产物预留。
// 权威检查仍在 AcceptExecution 的写事务内；预检让常见的拒绝不产生任何落盘字节。
func (s *Store) CheckExecutionAdmission(ctx context.Context, extra int64, adm ExecutionAdmission) error {
	active, used, err := executionAccounting(ctx, s.db)
	if err != nil {
		return err
	}
	return checkAdmission(active, used, extra, adm)
}

// ExecutionFileRefs 返回 DB 是否仍引用该 execution 的输入文件与产物文件；无记录则都为 false。
func (s *Store) ExecutionFileRefs(ctx context.Context, id string) (input, artifact bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT input_present = 1, artifact_state = 'available' FROM executions WHERE id = ?`, id).Scan(&input, &artifact)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	return input, artifact, err
}

// FinalizeUncollectedArtifacts 在产物期限结束时结束仍无收集结论的终止记录：标为不可用并释放预留。
// 单条条件更新，与迟到的 SetExecutionArtifact 互斥（谁先到谁生效），不会留下已记可用却被删的文件。
func (s *Store) FinalizeUncollectedArtifacts(ctx context.Context, cutoff string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE executions SET artifact_reason = 'collection_timeout'
WHERE state = 'terminated' AND terminated_at < ? AND artifact_state = 'unavailable' AND artifact_reason = 'not_collected'`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("finalize uncollected artifacts: %w", err)
	}
	return res.RowsAffected()
}

func executionAccounting(ctx context.Context, q queryer) (active int, usedBytes int64, err error) {
	err = q.QueryRowContext(ctx, `SELECT
  COALESCE(SUM(CASE WHEN state != 'terminated' THEN 1 ELSE 0 END), 0),
  COALESCE(SUM(
    CASE WHEN input_present = 1 THEN input_bytes ELSE 0 END
  + CASE WHEN artifact_state = 'available' THEN artifact_bytes ELSE 0 END
  + CASE WHEN state != 'terminated' OR (artifact_state = 'unavailable' AND artifact_reason = 'not_collected') THEN reserved_artifact_bytes ELSE 0 END), 0)
FROM executions`).Scan(&active, &usedBytes)
	if err != nil {
		return 0, 0, fmt.Errorf("execution accounting: %w", err)
	}
	return active, usedBytes, nil
}

// AcceptExecution 在一个写事务内完成：幂等查找（调用方 ID + 键）、并发与容量检查、插入。
// 同键同内容返回已有记录（created=false）；同键不同内容返回 ErrIdempotencyConflict。
func (s *Store) AcceptExecution(ctx context.Context, e Execution, adm ExecutionAdmission) (stored Execution, created bool, err error) {
	protocols, err := json.Marshal(e.Protocols)
	if err != nil {
		return Execution{}, false, fmt.Errorf("encode protocols: %w", err)
	}
	models, err := json.Marshal(e.Models)
	if err != nil {
		return Execution{}, false, fmt.Errorf("encode models: %w", err)
	}
	call, err := json.Marshal(e.Call)
	if err != nil {
		return Execution{}, false, err
	}
	deps, err := json.Marshal(e.Dependencies)
	if err != nil {
		return Execution{}, false, err
	}
	err = s.withImmediateTx(ctx, func(q queryer) error {
		existing, err := scanExecution(q.QueryRowContext(ctx, `SELECT `+executionColumns+` FROM executions WHERE caller_id = ? AND idempotency_key = ?`, e.CallerID, e.IdempotencyKey))
		switch {
		case err == nil:
			if existing.RequestHash != e.RequestHash {
				return ErrIdempotencyConflict
			}
			stored = existing
			return nil
		case !errors.Is(err, ErrNotFound):
			return err
		}
		active, used, err := executionAccounting(ctx, q)
		if err != nil {
			return err
		}
		if err := checkAdmission(active, used, e.InputBytes+e.ReservedArtifact, adm); err != nil {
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
		stored.InputPresent, stored.State = true, ExecutionAccepted
		stored.Artifact = ArtifactStatus{State: ArtifactUnavailable, Reason: ArtifactNotCollected}
		return nil
	})
	if err != nil {
		return Execution{}, false, err
	}
	return stored, created, nil
}

// FindExecutionByKey 按（调用方 ID，幂等键）查找；不存在返回 ErrNotFound。
func (s *Store) FindExecutionByKey(ctx context.Context, callerID, key string) (Execution, error) {
	return scanExecution(s.db.QueryRowContext(ctx, `SELECT `+executionColumns+` FROM executions WHERE caller_id = ? AND idempotency_key = ?`, callerID, key))
}

// GetExecution 只返回属于该调用方的记录。
func (s *Store) GetExecution(ctx context.Context, callerID, id string) (Execution, error) {
	return scanExecution(s.db.QueryRowContext(ctx, `SELECT `+executionColumns+` FROM executions WHERE caller_id = ? AND id = ?`, callerID, id))
}

func (s *Store) ExecutionByID(ctx context.Context, id string) (Execution, error) {
	return scanExecution(s.db.QueryRowContext(ctx, `SELECT `+executionColumns+` FROM executions WHERE id = ?`, id))
}

// MarkExecutionRunning 把已受理推进为运行中；其他状态返回 ErrConflict。
func (s *Store) MarkExecutionRunning(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE executions SET state = 'running' WHERE id = ? AND state = 'accepted'`, id)
	if err != nil {
		return fmt.Errorf("mark execution running: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	if _, err := s.ExecutionByID(ctx, id); err != nil {
		return err
	}
	return fmt.Errorf("execution %s is not accepted: %w", id, ErrConflict)
}

// TerminateExecution 写入终止事实。条件更新保证只有第一个写者生效：完成与取消竞态、
// 重复取消、对已终止记录的写入都返回现有记录且 applied=false，不改写。
// artifactReason 非空时，若收集尚无结论则同时把产物标为不可用（原因即该值）。
func (s *Store) TerminateExecution(ctx context.Context, id string, t Termination, artifactReason string) (e Execution, applied bool, err error) {
	var exitCode any
	if t.ExitCode != nil {
		exitCode = *t.ExitCode
	}
	res, err := s.db.ExecContext(ctx, `UPDATE executions SET
  state = 'terminated', terminated_at = ?, term_source = ?, term_reason = ?, exit_code = ?, term_signal = NULLIF(?, ''), oom_killed = ?,
  artifact_reason = CASE WHEN ? != '' AND artifact_state = 'unavailable' AND artifact_reason = 'not_collected' THEN ? ELSE artifact_reason END
WHERE id = ? AND state != 'terminated'`,
		t.At, t.Source, t.Reason, exitCode, t.Signal, t.OOM, artifactReason, artifactReason, id)
	if err != nil {
		return Execution{}, false, fmt.Errorf("terminate execution: %w", err)
	}
	n, _ := res.RowsAffected()
	e, err = s.ExecutionByID(ctx, id)
	return e, n == 1, err
}

// SetExecutionArtifact 记录产物已可用；仅在收集尚无结论时生效，否则 ErrConflict。
func (s *Store) SetExecutionArtifact(ctx context.Context, id string, bytes int64, sha256 string) error {
	return s.setArtifact(ctx, id, `UPDATE executions SET artifact_state = 'available', artifact_reason = '', artifact_bytes = ?, artifact_sha256 = ?
WHERE id = ? AND artifact_state = 'unavailable' AND artifact_reason = 'not_collected'`, bytes, sha256, id)
}

// FailExecutionArtifact 记录收集已无产物可交付及原因；仅在收集尚无结论时生效，否则 ErrConflict。
func (s *Store) FailExecutionArtifact(ctx context.Context, id, reason string) error {
	return s.setArtifact(ctx, id, `UPDATE executions SET artifact_reason = ?
WHERE id = ? AND artifact_state = 'unavailable' AND artifact_reason = 'not_collected'`, reason, id)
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
	return fmt.Errorf("execution %s artifact outcome already recorded: %w", id, ErrConflict)
}

// ExecutionFiles 标出某条已过产物期限的记录仍持有的文件。
type ExecutionFiles struct {
	ID                string
	InputPresent      bool
	ArtifactAvailable bool
}

// ListExecutionsPastArtifactRetention 返回终止早于 cutoff 且仍持有文件的记录。
func (s *Store) ListExecutionsPastArtifactRetention(ctx context.Context, cutoff string) ([]ExecutionFiles, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, input_present, artifact_state = 'available' FROM executions
WHERE state = 'terminated' AND terminated_at < ? AND (input_present = 1 OR artifact_state = 'available') ORDER BY terminated_at`, cutoff)
	if err != nil {
		return nil, fmt.Errorf("list expired execution files: %w", err)
	}
	defer rows.Close()
	var out []ExecutionFiles
	for rows.Next() {
		var f ExecutionFiles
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
  artifact_state = CASE WHEN artifact_state = 'available' THEN 'expired' ELSE artifact_state END,
  artifact_reason = CASE WHEN artifact_state = 'available' THEN 'retention_elapsed' ELSE artifact_reason END,
  artifact_bytes = CASE WHEN artifact_state = 'available' THEN 0 ELSE artifact_bytes END
WHERE id = ? AND state = 'terminated'`, id)
	if err != nil {
		return fmt.Errorf("mark execution files removed: %w", err)
	}
	return nil
}

// DeleteExecutionsPastRecordRetention 删除终止早于 cutoff 且已不持有文件的记录；幂等键随记录一并失效。
func (s *Store) DeleteExecutionsPastRecordRetention(ctx context.Context, cutoff string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM executions
WHERE state = 'terminated' AND terminated_at < ? AND input_present = 0 AND artifact_state != 'available' AND (creation_started = 0 OR resources_cleaned = 1)`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("delete expired executions: %w", err)
	}
	return res.RowsAffected()
}

// RequestExecutionCancel records the first intent without changing termination or admission accounting.
func (s *Store) RequestExecutionCancel(ctx context.Context, callerID, id, at string) (Execution, error) {
	if _, err := s.db.ExecContext(ctx, `UPDATE executions SET cancel_requested_at = ? WHERE caller_id = ? AND id = ? AND state != 'terminated' AND cancel_requested_at = ''`, at, callerID, id); err != nil {
		return Execution{}, fmt.Errorf("request execution cancellation: %w", err)
	}
	return s.GetExecution(ctx, callerID, id)
}

func (s *Store) ListExecutionWork(ctx context.Context) ([]Execution, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+executionColumns+` FROM executions WHERE resources_cleaned = 0 ORDER BY created_at`)
	if err != nil {
		return nil, fmt.Errorf("list execution work: %w", err)
	}
	defer rows.Close()
	var out []Execution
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
	res, err := s.db.ExecContext(ctx, `UPDATE executions SET creation_started = 1, token_sha256 = ?, gateway_instance = ? WHERE id = ? AND creation_started = 0 AND state = 'accepted' AND cancel_requested_at = ''`, hash, instance, id)
	if err != nil {
		return fmt.Errorf("begin execution creation: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrConflict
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
	_, err := s.db.ExecContext(ctx, `UPDATE executions SET resources_cleaned = ? WHERE id = ? AND state = 'terminated'`, cleaned, id)
	if err != nil {
		return fmt.Errorf("mark execution cleanup: %w", err)
	}
	return nil
}
