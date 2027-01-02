package sqlite

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

const sandboxColumns = `id, caller_id, create_key, request_fingerprint, creation_id,
 request_defaults_json, template_name, network, resource_profile,
 template_snapshot_json, template_env_json, labels_json,
 queue_timeout_seconds, provisioning_timeout_seconds, idle_timeout_seconds, ttl_seconds,
 daemon_exec_max_timeout_seconds,
 state, termination_reason, write_fenced,
 created_at, queue_deadline_at, dequeued_at, provisioning_deadline_at,
 ready_at, deadline_at, cancel_requested_at, terminated_at, cleaned_at, retention_expires_at,
 secret_name, secret_uid, secret_op, secret_cleaned,
 pod_name, pod_uid, pod_op, pod_cleaned,
 gateway_policy_fingerprint, gateway_auth_op, gateway_instance_id, gateway_token_sha256, gateway_auth_cleaned,
 unresolved_since, unresolved_detail, updated_at`

func scanSandbox(row rowScanner) (sandbox.Sandbox, error) {
	var s sandbox.Sandbox
	var defaultsJSON, snapJSON, envJSON, labelsJSON string
	var termReason, dequeuedAt, provDeadlineAt, readyAt, deadlineAt, cancelAt, terminatedAt, cleanedAt, retentionAt sql.NullString
	var secretUID, podUID, unresolvedSince, unresolvedDetail sql.NullString
	var gwPolicyFP, gwInstanceID, gwTokenSHA sql.NullString
	var writeFenced, secretCleaned, podCleaned, gwCleaned int
	if err := row.Scan(
		&s.ID, &s.CallerID, &s.CreateKey, &s.RequestFingerprint, &s.CreationID,
		&defaultsJSON, &s.TemplateName, &s.Network, &s.ResourceProfile,
		&snapJSON, &envJSON, &labelsJSON,
		&s.QueueTimeoutSeconds, &s.ProvisioningTimeoutSeconds, &s.IdleTimeoutSeconds, &s.TTLSeconds,
		&s.DaemonExecMaxTimeoutSeconds,
		&s.State, &termReason, &writeFenced,
		&s.CreatedAt, &s.QueueDeadlineAt, &dequeuedAt, &provDeadlineAt,
		&readyAt, &deadlineAt, &cancelAt, &terminatedAt, &cleanedAt, &retentionAt,
		&s.SecretName, &secretUID, &s.SecretOp, &secretCleaned,
		&s.PodName, &podUID, &s.PodOp, &podCleaned,
		&gwPolicyFP, &s.GatewayAuthOp, &gwInstanceID, &gwTokenSHA, &gwCleaned,
		&unresolvedSince, &unresolvedDetail, &s.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return sandbox.Sandbox{}, sandbox.ErrNotFound
		}
		return sandbox.Sandbox{}, fmt.Errorf("scan sandbox: %w", err)
	}
	if err := json.Unmarshal([]byte(defaultsJSON), &s.RequestDefaults); err != nil {
		return sandbox.Sandbox{}, fmt.Errorf("decode sandbox request defaults: %w", err)
	}
	if err := json.Unmarshal([]byte(snapJSON), &s.TemplateSnapshot); err != nil {
		return sandbox.Sandbox{}, fmt.Errorf("decode sandbox template snapshot: %w", err)
	}
	if err := json.Unmarshal([]byte(envJSON), &s.TemplateEnv); err != nil {
		return sandbox.Sandbox{}, fmt.Errorf("decode sandbox template env: %w", err)
	}
	if err := json.Unmarshal([]byte(labelsJSON), &s.Labels); err != nil {
		return sandbox.Sandbox{}, fmt.Errorf("decode sandbox labels: %w", err)
	}
	if s.Labels == nil {
		s.Labels = map[string]string{}
	}
	s.WriteFenced = writeFenced == 1
	s.TerminationReason = termReason.String
	s.DequeuedAt = dequeuedAt.String
	s.ProvisioningDeadlineAt = provDeadlineAt.String
	s.ReadyAt = readyAt.String
	s.DeadlineAt = deadlineAt.String
	s.CancelRequestedAt = cancelAt.String
	s.TerminatedAt = terminatedAt.String
	s.CleanedAt = cleanedAt.String
	s.RetentionExpiresAt = retentionAt.String
	s.SecretUID = secretUID.String
	s.SecretCleaned = secretCleaned == 1
	s.PodUID = podUID.String
	s.PodCleaned = podCleaned == 1
	s.GatewayPolicyFingerprint = gwPolicyFP.String
	s.GatewayInstanceID = gwInstanceID.String
	s.GatewayTokenSHA256 = gwTokenSHA.String
	s.GatewayAuthCleaned = gwCleaned == 1
	s.UnresolvedSince = unresolvedSince.String
	s.UnresolvedDetail = unresolvedDetail.String
	return s, nil
}

// AcceptSandbox atomically looks up (caller_id, create_key) first—even when queues are full
// or templates changed—comparing against the stored original defaults snapshot before admitting
// any new queued Sandbox record.
func (s *Store) AcceptSandbox(ctx context.Context, params sandbox.AcceptParams) (stored sandbox.Sandbox, created bool, err error) {
	err = s.withImmediateTx(ctx, func(q queryer) error {
		existing, lookupErr := scanSandbox(q.QueryRowContext(ctx,
			`SELECT `+sandboxColumns+` FROM sandboxes WHERE caller_id = ? AND create_key = ?`,
			params.CallerID, params.CreateKey))
		switch {
		case lookupErr == nil:
			fp, fpErr := sandbox.ComputeCreateFingerprint(params.Request, existing.RequestDefaults)
			if fpErr != nil {
				return fpErr
			}
			if fp != existing.RequestFingerprint {
				return sandbox.ErrIdempotencyConflict
			}
			stored = existing
			created = false
			return nil
		case !errors.Is(lookupErr, sandbox.ErrNotFound):
			return lookupErr
		}

		var globalQueued, callerQueued int
		if err := q.QueryRowContext(ctx,
			`SELECT COUNT(*), COALESCE(SUM(CASE WHEN caller_id = ? THEN 1 ELSE 0 END), 0) FROM sandboxes WHERE state = ?`,
			params.CallerID, sandbox.StateQueued).Scan(&globalQueued, &callerQueued); err != nil {
			return fmt.Errorf("count queued sandboxes: %w", err)
		}

		caller, err := activeCaller(ctx, q, params.CallerID)
		if err != nil {
			return err
		}
		tmpl, daemonReady, err := lookupEnabledTemplate(ctx, q, params.Request.Template)
		if err != nil {
			return err
		}
		rec, prepErr := params.PrepareNew(caller, tmpl, daemonReady, globalQueued, callerQueued)
		if prepErr != nil {
			return prepErr
		}

		defaultsRaw, err := json.Marshal(rec.RequestDefaults)
		if err != nil {
			return fmt.Errorf("encode request defaults: %w", err)
		}
		snapRaw, err := json.Marshal(rec.TemplateSnapshot)
		if err != nil {
			return fmt.Errorf("encode template snapshot: %w", err)
		}
		envMap := rec.TemplateEnv
		if envMap == nil {
			envMap = map[string]string{}
		}
		envRaw, err := json.Marshal(envMap)
		if err != nil {
			return fmt.Errorf("encode template env: %w", err)
		}
		labelsMap := rec.Labels
		if labelsMap == nil {
			labelsMap = map[string]string{}
		}
		labelsRaw, err := json.Marshal(labelsMap)
		if err != nil {
			return fmt.Errorf("encode labels: %w", err)
		}

		if _, err := q.ExecContext(ctx, `INSERT INTO sandboxes (
			id, caller_id, create_key, request_fingerprint, creation_id,
			request_defaults_json, template_name, network, resource_profile,
			template_snapshot_json, template_env_json, labels_json,
			queue_timeout_seconds, provisioning_timeout_seconds, idle_timeout_seconds, ttl_seconds,
			state, write_fenced, created_at, queue_deadline_at,
			secret_name, secret_op, secret_cleaned,
			pod_name, pod_op, pod_cleaned,
			gateway_policy_fingerprint, gateway_auth_op, gateway_auth_cleaned,
			updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?, 0, ?, ?, 0, ?, ?, 1, ?)`,
			rec.ID, rec.CallerID, rec.CreateKey, rec.RequestFingerprint, rec.CreationID,
			string(defaultsRaw), rec.TemplateName, rec.Network, rec.ResourceProfile,
			string(snapRaw), string(envRaw), string(labelsRaw),
			rec.QueueTimeoutSeconds, rec.ProvisioningTimeoutSeconds, rec.IdleTimeoutSeconds, rec.TTLSeconds,
			sandbox.StateQueued, rec.CreatedAt, rec.QueueDeadlineAt,
			rec.SecretName, sandbox.OpNeverStarted,
			rec.PodName, sandbox.OpNeverStarted,
			nullableString(rec.GatewayPolicyFingerprint), sandbox.OpNeverStarted,
			rec.UpdatedAt,
		); err != nil {
			return fmt.Errorf("insert sandbox: %w", err)
		}
		stored = rec
		stored.State = sandbox.StateQueued
		stored.DaemonExecMaxTimeoutSeconds = daemonv1.LegacyExecMaxTimeoutSeconds
		stored.SecretOp = sandbox.OpNeverStarted
		stored.PodOp = sandbox.OpNeverStarted
		stored.GatewayAuthOp = sandbox.OpNeverStarted
		stored.GatewayAuthCleaned = true
		if stored.Labels == nil {
			stored.Labels = map[string]string{}
		}
		created = true
		return nil
	})
	if err != nil {
		return sandbox.Sandbox{}, false, err
	}
	return stored, created, nil
}

func (s *Store) SandboxExistsForCaller(ctx context.Context, callerID, id string) error {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM sandboxes WHERE id = ? AND caller_id = ?`, id, callerID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return sandbox.ErrNotFound
	}
	return err
}

func (s *Store) SandboxExecExistsForCaller(ctx context.Context, callerID, sandboxID, execID string) error {
	var one int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM sandbox_execs e JOIN sandboxes s ON s.id = e.sandbox_id
		 WHERE e.exec_id = ? AND e.sandbox_id = ? AND e.caller_id = ? AND s.caller_id = ?`,
		execID, sandboxID, callerID, callerID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return sandbox.ErrNotFound
	}
	return err
}

func (s *Store) GetSandbox(ctx context.Context, callerID, id string) (sandbox.Sandbox, error) {
	return scanSandbox(s.db.QueryRowContext(ctx,
		`SELECT `+sandboxColumns+` FROM sandboxes WHERE id = ? AND caller_id = ?`, id, callerID))
}

func (s *Store) GetSandboxByCreateKey(ctx context.Context, callerID, createKey string) (sandbox.Sandbox, error) {
	return scanSandbox(s.db.QueryRowContext(ctx,
		`SELECT `+sandboxColumns+` FROM sandboxes WHERE caller_id = ? AND create_key = ?`, callerID, createKey))
}

func (s *Store) GetSandboxInternal(ctx context.Context, id string) (sandbox.Sandbox, error) {
	return scanSandbox(s.db.QueryRowContext(ctx,
		`SELECT `+sandboxColumns+` FROM sandboxes WHERE id = ?`, id))
}

type sandboxCursor struct {
	CreatedAt string `json:"createdAt"`
	ID        string `json:"id"`
}

func encodeSandboxCursor(c sandboxCursor) (string, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("encode sandbox cursor: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func decodeSandboxCursor(token string) (sandboxCursor, error) {
	if token == "" {
		return sandboxCursor{}, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return sandboxCursor{}, &sandbox.ValidationError{Message: "invalid cursor"}
	}
	var c sandboxCursor
	if err := json.Unmarshal(raw, &c); err != nil || c.CreatedAt == "" || c.ID == "" {
		return sandboxCursor{}, &sandbox.ValidationError{Message: "invalid cursor"}
	}
	return c, nil
}

func (s *Store) ListSandboxes(ctx context.Context, filter sandbox.ListFilter) (sandbox.StoredPage, error) {
	limit := filter.Limit
	if limit == 0 {
		limit = sandbox.DefaultListLimit
	}
	if limit < 1 || limit > sandbox.MaxListLimit {
		return sandbox.StoredPage{}, &sandbox.ValidationError{Message: "limit out of range"}
	}
	cursor, err := decodeSandboxCursor(filter.Cursor)
	if err != nil {
		return sandbox.StoredPage{}, err
	}
	conditions := []string{"caller_id = ?"}
	args := []any{filter.CallerID}
	if filter.State != "" {
		conditions = append(conditions, "state = ?")
		args = append(args, filter.State)
	}
	for key, value := range filter.Labels {
		conditions = append(conditions, "EXISTS (SELECT 1 FROM json_each(labels_json) WHERE key = ? AND value = ?)")
		args = append(args, key, value)
	}
	if cursor.CreatedAt != "" {
		conditions = append(conditions, "(created_at, id) > (?, ?)")
		args = append(args, cursor.CreatedAt, cursor.ID)
	}
	query := `SELECT ` + sandboxColumns + ` FROM sandboxes WHERE ` + strings.Join(conditions, " AND ") +
		` ORDER BY created_at ASC, id ASC LIMIT ?`
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return sandbox.StoredPage{}, fmt.Errorf("list sandboxes: %w", err)
	}
	defer rows.Close()
	items := make([]sandbox.Sandbox, 0, limit)
	for rows.Next() {
		item, err := scanSandbox(rows)
		if err != nil {
			return sandbox.StoredPage{}, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return sandbox.StoredPage{}, fmt.Errorf("iterate sandboxes: %w", err)
	}
	page := sandbox.StoredPage{Items: items}
	if len(items) > limit {
		last := items[limit-1]
		page.Items = items[:limit]
		page.NextCursor, err = encodeSandboxCursor(sandboxCursor{CreatedAt: last.CreatedAt, ID: last.ID})
		if err != nil {
			return sandbox.StoredPage{}, err
		}
	}
	return page, nil
}

// RequestDeleteSandbox records idempotent caller cancellation/deletion without holding
// any external locks or overwriting an already-set terminationReason.
func (s *Store) RequestDeleteSandbox(ctx context.Context, callerID, id string, now time.Time) (out sandbox.Sandbox, status int, err error) {
	nowUTC := now.UTC().Truncate(time.Second)
	nowStr := sandbox.FormatTimestamp(nowUTC)
	retStr := sandbox.FormatTimestamp(nowUTC.Add(sandbox.RetentionWindow))
	err = s.withImmediateTx(ctx, func(q queryer) error {
		cur, lookupErr := scanSandbox(q.QueryRowContext(ctx,
			`SELECT `+sandboxColumns+` FROM sandboxes WHERE id = ? AND caller_id = ?`, id, callerID))
		if lookupErr != nil {
			return lookupErr
		}
		switch cur.State {
		case sandbox.StateQueued:
			if _, err := q.ExecContext(ctx, `UPDATE sandboxes SET
				state = ?,
				termination_reason = COALESCE(termination_reason, ?),
				cancel_requested_at = COALESCE(cancel_requested_at, ?),
				terminated_at = COALESCE(terminated_at, ?),
				cleaned_at = ?,
				retention_expires_at = ?,
				secret_cleaned = 1,
				pod_cleaned = 1,
				gateway_auth_cleaned = 1,
				updated_at = ?
				WHERE id = ? AND caller_id = ? AND state = ?`,
				sandbox.StateCancelled, sandbox.ReasonCancelledInQueue, nowStr, nowStr, nowStr, retStr, nowStr,
				id, callerID, sandbox.StateQueued); err != nil {
				return fmt.Errorf("cancel queued sandbox: %w", err)
			}
			status = http.StatusOK
		case sandbox.StateProvisioning:
			if _, err := q.ExecContext(ctx, `UPDATE sandboxes SET
				state = ?,
				termination_reason = COALESCE(termination_reason, ?),
				cancel_requested_at = COALESCE(cancel_requested_at, ?),
				updated_at = ?
				WHERE id = ? AND caller_id = ? AND state = ?`,
				sandbox.StateTerminating, sandbox.ReasonCancelledDuringProvisioning, nowStr, nowStr,
				id, callerID, sandbox.StateProvisioning); err != nil {
				return fmt.Errorf("cancel provisioning sandbox: %w", err)
			}
			status = http.StatusAccepted
		case sandbox.StateReady:
			if _, err := q.ExecContext(ctx, `UPDATE sandboxes SET
				state = ?,
				termination_reason = COALESCE(termination_reason, ?),
				cancel_requested_at = COALESCE(cancel_requested_at, ?),
				updated_at = ?
				WHERE id = ? AND caller_id = ? AND state = ?`,
				sandbox.StateTerminating, sandbox.ReasonDeletedByCaller, nowStr, nowStr,
				id, callerID, sandbox.StateReady); err != nil {
				return fmt.Errorf("delete ready sandbox: %w", err)
			}
			status = http.StatusAccepted
		case sandbox.StateTerminating:
			if cur.CancelRequestedAt != "" {
				// Repeated DELETE on terminating is strictly read-only so retries
				// never reset updated_at or starve the unresolved visibility window.
				out = cur
				status = http.StatusAccepted
				return nil
			}
			// First caller DELETE after an internal termination records cancel_requested_at
			// without touching updated_at so cleanup progress timing stays accurate.
			if _, err := q.ExecContext(ctx, `UPDATE sandboxes SET
				cancel_requested_at = ?
				WHERE id = ? AND caller_id = ? AND state = ? AND cancel_requested_at IS NULL`,
				nowStr, id, callerID, sandbox.StateTerminating); err != nil {
				return fmt.Errorf("record delete intent on terminating sandbox: %w", err)
			}
			status = http.StatusAccepted
		default:
			// Already terminated or cancelled: immutable.
			out = cur
			status = http.StatusOK
			return nil
		}
		updated, readErr := scanSandbox(q.QueryRowContext(ctx,
			`SELECT `+sandboxColumns+` FROM sandboxes WHERE id = ? AND caller_id = ?`, id, callerID))
		if readErr != nil {
			return readErr
		}
		out = updated
		return nil
	})
	if err != nil {
		return sandbox.Sandbox{}, 0, err
	}
	return out, status, nil
}

// ClaimNextQueuedSandbox expires timed-out queued rows and atomically claims the oldest
// eligible queued sandbox whose caller is currently authorized and under active quota.
// It streams only lightweight scheduling columns and stops on the first eligible hit.
func (s *Store) ClaimNextQueuedSandbox(ctx context.Context, now time.Time, globalMaxActive int, callerPolicy func(caller sandbox.CallerPolicy, network string) sandbox.DequeueDecision) (claimed bool, err error) {
	nowUTC := now.UTC().Truncate(time.Second)
	nowStr := sandbox.FormatTimestamp(nowUTC)
	retStr := sandbox.FormatTimestamp(nowUTC.Add(sandbox.RetentionWindow))

	err = s.withImmediateTx(ctx, func(q queryer) error {
		if _, err := q.ExecContext(ctx, `UPDATE sandboxes SET
			state = ?,
			termination_reason = COALESCE(termination_reason, ?),
			terminated_at = COALESCE(terminated_at, ?),
			cleaned_at = ?,
			retention_expires_at = ?,
			secret_cleaned = 1,
			pod_cleaned = 1,
			gateway_auth_cleaned = 1,
			updated_at = ?
			WHERE state = ? AND queue_deadline_at <= ?`,
			sandbox.StateCancelled, sandbox.ReasonQueueTimeout, nowStr, nowStr, retStr, nowStr,
			sandbox.StateQueued, nowStr); err != nil {
			return fmt.Errorf("expire queued sandboxes during dequeue: %w", err)
		}

		if globalMaxActive <= 0 {
			return nil
		}

		activeRows, err := q.QueryContext(ctx,
			`SELECT caller_id, COUNT(*) FILTER (WHERE pod_cleaned = 0 OR secret_cleaned = 0),
			        COUNT(*) FILTER (WHERE pod_cleaned = 1 AND secret_cleaned = 1 AND gateway_auth_cleaned = 0)
			 FROM sandboxes WHERE state IN (?, ?, ?) GROUP BY caller_id`,
			sandbox.StateProvisioning, sandbox.StateReady, sandbox.StateTerminating)
		if err != nil {
			return fmt.Errorf("count active sandboxes: %w", err)
		}
		type usage struct{ active, pendingRevokes int }
		var global usage
		byCaller := make(map[string]usage)
		for activeRows.Next() {
			var cid string
			var u usage
			if err := activeRows.Scan(&cid, &u.active, &u.pendingRevokes); err != nil {
				activeRows.Close()
				return fmt.Errorf("scan active sandbox count: %w", err)
			}
			byCaller[cid] = u
			global.active += u.active
			global.pendingRevokes += u.pendingRevokes
		}
		if err := activeRows.Err(); err != nil {
			activeRows.Close()
			return fmt.Errorf("iterate active sandbox counts: %w", err)
		}
		activeRows.Close()

		if global.active >= globalMaxActive {
			return nil
		}

		queuedRows, err := q.QueryContext(ctx,
			`SELECT `+callerColumns+`, s.id, s.network, COALESCE(s.gateway_policy_fingerprint, ''), s.ttl_seconds, s.provisioning_timeout_seconds
			 FROM sandboxes s JOIN sandbox_callers c USING (caller_id)
			 WHERE s.state = ? AND `+eligibleCaller+`
			 ORDER BY s.created_at ASC, s.rowid ASC`,
			sandbox.StateQueued)
		if err != nil {
			return fmt.Errorf("list queued sandboxes for dequeue: %w", err)
		}
		var (
			selectedID   string
			selectedTTL  int
			selectedProv int
		)
		for queuedRows.Next() {
			var id, network, policyFP string
			var ttlSec, provSec int
			caller, err := scanCaller(queuedRows, &id, &network, &policyFP, &ttlSec, &provSec)
			if err != nil {
				queuedRows.Close()
				return fmt.Errorf("scan queued sandbox candidate: %w", err)
			}
			if !daemonv1.IsValidNetwork(network) {
				continue
			}
			decision := callerPolicy(caller, network)
			if !decision.Authorized || decision.MaxActive <= 0 {
				continue
			}
			u := byCaller[caller.CallerID]
			if u.active >= decision.MaxActive {
				continue
			}
			if daemonv1.NetworkRequiresGateway(network) {
				// Allow one wave of outstanding revocations, plus already active
				// work. Skip blocked candidates so non-model work can still run.
				if global.pendingRevokes >= globalMaxActive || u.pendingRevokes >= decision.MaxActive ||
					policyFP == "" || decision.GatewayPolicyFingerprint != policyFP {
					continue
				}
			}
			selectedID, selectedTTL, selectedProv = id, ttlSec, provSec
			break
		}
		iterErr := queuedRows.Err()
		queuedRows.Close()
		if iterErr != nil {
			return fmt.Errorf("iterate queued sandboxes: %w", iterErr)
		}
		if selectedID == "" {
			return nil
		}

		deadlineAt := nowUTC.Add(time.Duration(selectedTTL) * time.Second)
		provDeadline := nowUTC.Add(time.Duration(selectedProv) * time.Second)
		if provDeadline.After(deadlineAt) {
			provDeadline = deadlineAt
		}
		deadlineStr := sandbox.FormatTimestamp(deadlineAt)
		provDeadlineStr := sandbox.FormatTimestamp(provDeadline)
		res, err := q.ExecContext(ctx, `UPDATE sandboxes SET
			state = ?,
			dequeued_at = ?,
			deadline_at = ?,
			provisioning_deadline_at = ?,
			updated_at = ?
			WHERE id = ? AND state = ?`,
			sandbox.StateProvisioning, nowStr, deadlineStr, provDeadlineStr, nowStr,
			selectedID, sandbox.StateQueued)
		if err != nil {
			return fmt.Errorf("dequeue sandbox %s: %w", selectedID, err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			claimed = true
		}
		return nil
	})
	return claimed, err
}

// ListActiveSandboxes returns lightweight scheduling refs for all non-terminal, non-queued rows.
func (s *Store) ListActiveSandboxes(ctx context.Context) ([]sandbox.ActiveSandboxRef, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, state, COALESCE(unresolved_since, ''), pod_cleaned AND secret_cleaned,
		        gateway_auth_op = ? AND gateway_auth_cleaned = 0,
		        EXISTS (SELECT 1 FROM sandbox_uploads u WHERE u.sandbox_id = sandboxes.id AND u.status IN (?, ?)),
		        EXISTS (SELECT 1 FROM sandbox_execs e WHERE e.sandbox_id = sandboxes.id AND e.dispatch_confirmed = 0 AND e.status IN (?, ?))
		 FROM sandboxes WHERE state IN (?, ?, ?)
		 ORDER BY updated_at ASC, id ASC`,
		sandbox.OpUnknown, sandbox.UploadStatusStarting, sandbox.UploadStatusUnknown,
		sandbox.ExecStatusStarting, sandbox.ExecStatusUnknown,
		sandbox.StateProvisioning, sandbox.StateReady, sandbox.StateTerminating)
	if err != nil {
		return nil, fmt.Errorf("list active sandboxes: %w", err)
	}
	defer rows.Close()
	var out []sandbox.ActiveSandboxRef
	for rows.Next() {
		var ref sandbox.ActiveSandboxRef
		var hasPendingUpload, hasPendingExec int
		if err := rows.Scan(&ref.ID, &ref.State, &ref.UnresolvedSince, &ref.PhysicalCleaned, &ref.UnknownRegistration, &hasPendingUpload, &hasPendingExec); err != nil {
			return nil, fmt.Errorf("scan active sandbox ref: %w", err)
		}
		ref.HasPendingUpload = hasPendingUpload == 1
		ref.HasPendingExec = hasPendingExec == 1
		out = append(out, ref)
	}
	return out, rows.Err()
}

func (s *Store) BeginGatewayAuthRegister(ctx context.Context, id, instanceID, tokenSHA256 string, now time.Time) (bool, error) {
	nowStr := sandbox.FormatTimestamp(now)
	res, err := s.db.ExecContext(ctx,
		`UPDATE sandboxes SET
			gateway_auth_op = ?,
			gateway_instance_id = ?,
			gateway_token_sha256 = ?,
			gateway_auth_cleaned = 0,
			updated_at = ?
		 WHERE id = ? AND state = ? AND network IN (?, ?) AND gateway_auth_op = ?`,
		sandbox.OpUnknown, instanceID, tokenSHA256, nowStr,
		id, sandbox.StateProvisioning, sandbox.NetworkGatewayOnly, sandbox.NetworkInternetGateway, sandbox.OpNeverStarted)
	if err != nil {
		return false, fmt.Errorf("begin sandbox gateway auth register: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *Store) ConfirmGatewayAuthRegister(ctx context.Context, id, instanceID string, now time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE sandboxes SET gateway_auth_op = ?, gateway_instance_id = ?, updated_at = ?
		 WHERE id = ? AND gateway_auth_op = ?`,
		sandbox.OpSucceeded, instanceID, sandbox.FormatTimestamp(now), id, sandbox.OpUnknown)
	if err != nil {
		return fmt.Errorf("confirm sandbox gateway registration: %w", err)
	}
	return nil
}

// A confirmed rejection ends provisioning in the same write. A concurrent
// DELETE may already own the termination reason, but no revocation is owed.
func (s *Store) RejectGatewayAuthRegister(ctx context.Context, id, reason string, now time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE sandboxes SET gateway_auth_op = ?, gateway_auth_cleaned = 1,
			state = ?, termination_reason = COALESCE(termination_reason, ?), updated_at = ?
		 WHERE id = ? AND gateway_auth_op = ? AND state IN (?, ?)`,
		sandbox.OpRejected, sandbox.StateTerminating, reason, sandbox.FormatTimestamp(now),
		id, sandbox.OpUnknown, sandbox.StateProvisioning, sandbox.StateTerminating)
	if err != nil {
		return fmt.Errorf("reject sandbox gateway registration: %w", err)
	}
	return nil
}

func (s *Store) MarkSandboxGatewayAuthCleaned(ctx context.Context, id string, now time.Time) error {
	nowStr := sandbox.FormatTimestamp(now)
	_, err := s.db.ExecContext(ctx,
		`UPDATE sandboxes SET gateway_auth_cleaned = 1, updated_at = ?
		 WHERE id = ? AND gateway_auth_cleaned = 0`, nowStr, id)
	if err != nil {
		return fmt.Errorf("mark sandbox gateway auth cleaned: %w", err)
	}
	return nil
}

func (s *Store) BeginSecretCreate(ctx context.Context, id string, now time.Time) (bool, error) {
	nowStr := sandbox.FormatTimestamp(now)
	res, err := s.db.ExecContext(ctx,
		`UPDATE sandboxes SET secret_op = ?, updated_at = ?
		 WHERE id = ? AND state = ? AND secret_op = ?
		   AND (
		     network IN (?, ?)
		     OR (network IN (?, ?) AND gateway_auth_op = ?)
		   )`,
		sandbox.OpUnknown, nowStr, id, sandbox.StateProvisioning, sandbox.OpNeverStarted,
		sandbox.NetworkNone, sandbox.NetworkInternet,
		sandbox.NetworkGatewayOnly, sandbox.NetworkInternetGateway, sandbox.OpSucceeded)
	if err != nil {
		return false, fmt.Errorf("begin sandbox secret create: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *Store) RecordSecretOutcome(ctx context.Context, id, op, uid string, cleaned bool, now time.Time) error {
	nowStr := sandbox.FormatTimestamp(now)
	cleanedInt := 0
	if cleaned {
		cleanedInt = 1
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE sandboxes SET
			secret_op = ?,
			secret_uid = CASE WHEN COALESCE(secret_uid, '') = '' AND ? != '' THEN ? ELSE secret_uid END,
			secret_cleaned = CASE WHEN ? = 1 THEN 1 ELSE secret_cleaned END,
			updated_at = ?
		 WHERE id = ? AND secret_op IN (?, ?)`,
		op, uid, uid, cleanedInt, nowStr, id, sandbox.OpUnknown, sandbox.OpNeverStarted)
	if err != nil {
		return fmt.Errorf("record sandbox secret outcome: %w", err)
	}
	return nil
}

func (s *Store) BeginPodCreate(ctx context.Context, id string, now time.Time) (bool, error) {
	nowStr := sandbox.FormatTimestamp(now)
	res, err := s.db.ExecContext(ctx,
		`UPDATE sandboxes SET pod_op = ?, updated_at = ?
		 WHERE id = ? AND state = ? AND secret_op = ? AND pod_op = ?`,
		sandbox.OpUnknown, nowStr, id, sandbox.StateProvisioning, sandbox.OpSucceeded, sandbox.OpNeverStarted)
	if err != nil {
		return false, fmt.Errorf("begin sandbox pod create: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *Store) RecordPodOutcome(ctx context.Context, id, op, uid string, cleaned bool, now time.Time) error {
	nowStr := sandbox.FormatTimestamp(now)
	cleanedInt := 0
	if cleaned {
		cleanedInt = 1
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE sandboxes SET
			pod_op = ?,
			pod_uid = CASE WHEN COALESCE(pod_uid, '') = '' AND ? != '' THEN ? ELSE pod_uid END,
			pod_cleaned = CASE WHEN ? = 1 THEN 1 ELSE pod_cleaned END,
			updated_at = ?
		 WHERE id = ? AND pod_op IN (?, ?)`,
		op, uid, uid, cleanedInt, nowStr, id, sandbox.OpUnknown, sandbox.OpNeverStarted)
	if err != nil {
		return fmt.Errorf("record sandbox pod outcome: %w", err)
	}
	return nil
}

func (s *Store) MarkSandboxReady(ctx context.Context, id, podUID string, daemonLimit int, now time.Time) (bool, error) {
	nowStr := sandbox.FormatTimestamp(now)
	res, err := s.db.ExecContext(ctx,
		`UPDATE sandboxes SET
			state = ?,
			ready_at = ?,
			daemon_exec_max_timeout_seconds = ?,
			updated_at = ?
		 WHERE id = ? AND state = ? AND pod_uid = ?
		   AND cancel_requested_at IS NULL
		   AND provisioning_deadline_at > ?
		   AND deadline_at > ?`,
		sandbox.StateReady, nowStr, daemonLimit, nowStr,
		id, sandbox.StateProvisioning, podUID, nowStr, nowStr)
	if err != nil {
		return false, fmt.Errorf("mark sandbox ready: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *Store) TransitionSandboxTerminating(ctx context.Context, id, fromState, reason string, podCleaned bool, now time.Time) (bool, error) {
	nowStr := sandbox.FormatTimestamp(now)
	cleanedInt := 0
	if podCleaned {
		cleanedInt = 1
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE sandboxes SET
			state = ?,
			termination_reason = COALESCE(termination_reason, ?),
			pod_cleaned = CASE WHEN ? = 1 THEN 1 ELSE pod_cleaned END,
			updated_at = ?
		 WHERE id = ? AND state = ?`,
		sandbox.StateTerminating, nullableString(reason), cleanedInt, nowStr, id, fromState)
	if err != nil {
		return false, fmt.Errorf("transition sandbox terminating: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *Store) SetSandboxTerminationReasonIfUnset(ctx context.Context, id, reason string, now time.Time) error {
	if reason == "" {
		return fmt.Errorf("set sandbox termination reason: reason is required")
	}
	nowStr := sandbox.FormatTimestamp(now)
	_, err := s.db.ExecContext(ctx,
		`UPDATE sandboxes SET
			termination_reason = ?,
			unresolved_since = NULL, unresolved_detail = NULL,
			updated_at = ?
		 WHERE id = ? AND state = ? AND termination_reason IS NULL`,
		reason, nowStr, id, sandbox.StateTerminating)
	if err != nil {
		return fmt.Errorf("set sandbox termination reason: %w", err)
	}
	return nil
}

func (s *Store) MarkSandboxPodCleaned(ctx context.Context, id string, now time.Time) error {
	nowStr := sandbox.FormatTimestamp(now)
	_, err := s.db.ExecContext(ctx,
		`UPDATE sandboxes SET pod_cleaned = 1, unresolved_since = NULL,
			unresolved_detail = NULL, updated_at = ? WHERE id = ?`, nowStr, id)
	if err != nil {
		return fmt.Errorf("mark sandbox pod cleaned: %w", err)
	}
	return nil
}

func (s *Store) MarkSandboxSecretCleaned(ctx context.Context, id string, now time.Time) error {
	nowStr := sandbox.FormatTimestamp(now)
	_, err := s.db.ExecContext(ctx,
		`UPDATE sandboxes SET secret_cleaned = 1, unresolved_since = NULL,
			unresolved_detail = NULL, updated_at = ? WHERE id = ?`, nowStr, id)
	if err != nil {
		return fmt.Errorf("mark sandbox secret cleaned: %w", err)
	}
	return nil
}

func (s *Store) FinalizeSandboxTerminated(ctx context.Context, id string, now time.Time) (applied bool, err error) {
	nowUTC := now.UTC().Truncate(time.Second)
	nowStr := sandbox.FormatTimestamp(nowUTC)
	retStr := sandbox.FormatTimestamp(nowUTC.Add(sandbox.RetentionWindow))
	err = s.withImmediateTx(ctx, func(q queryer) error {
		res, err := q.ExecContext(ctx,
			`UPDATE sandboxes SET
				state = ?,
				terminated_at = COALESCE(terminated_at, ?),
				cleaned_at = ?,
				retention_expires_at = ?,
				unresolved_since = NULL,
				unresolved_detail = NULL,
				updated_at = ?
			 WHERE id = ? AND state = ? AND pod_cleaned = 1 AND secret_cleaned = 1 AND gateway_auth_cleaned = 1 AND termination_reason IS NOT NULL`,
			sandbox.StateTerminated, nowStr, nowStr, retStr, nowStr,
			id, sandbox.StateTerminating)
		if err != nil {
			return fmt.Errorf("finalize sandbox terminated: %w", err)
		}
		n, _ := res.RowsAffected()
		if n == 1 {
			applied = true
			if _, err := q.ExecContext(ctx,
				`UPDATE sandbox_uploads SET status = ?, updated_at = ?
				 WHERE sandbox_id = ? AND status = ?`,
				sandbox.UploadStatusUnknown, nowStr, id, sandbox.UploadStatusStarting); err != nil {
				return fmt.Errorf("finalize remaining starting sandbox uploads: %w", err)
			}
			var termReason sql.NullString
			if scanErr := q.QueryRowContext(ctx, `SELECT termination_reason FROM sandboxes WHERE id = ?`, id).Scan(&termReason); scanErr != nil {
				return fmt.Errorf("read sandbox termination_reason for finalization: %w", scanErr)
			}
			includeUnknown := termReason.String == sandbox.ReasonPodLost || termReason.String == sandbox.ReasonOOMKilled
			if err := finalizeSandboxExecsOnTerminationLocked(ctx, q, id, includeUnknown, nowStr); err != nil {
				return err
			}
		}
		return nil
	})
	return applied, err
}

func (s *Store) MarkSandboxUnresolved(ctx context.Context, id, detail string, now time.Time) (bool, error) {
	nowStr := sandbox.FormatTimestamp(now)
	res, err := s.db.ExecContext(ctx,
		`UPDATE sandboxes SET
			unresolved_since = COALESCE(unresolved_since, ?),
			unresolved_detail = ?,
			updated_at = ?
		 WHERE id = ? AND state = ? AND (unresolved_since IS NULL OR COALESCE(unresolved_detail, '') != ?)`,
		nowStr, detail, nowStr, id, sandbox.StateTerminating, detail)
	if err != nil {
		return false, fmt.Errorf("mark sandbox unresolved: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *Store) ClearSandboxUnresolved(ctx context.Context, id string, now time.Time) error {
	nowStr := sandbox.FormatTimestamp(now)
	_, err := s.db.ExecContext(ctx,
		`UPDATE sandboxes SET unresolved_since = NULL, unresolved_detail = NULL, updated_at = ? WHERE id = ? AND unresolved_since IS NOT NULL`,
		nowStr, id)
	if err != nil {
		return fmt.Errorf("clear sandbox unresolved: %w", err)
	}
	return nil
}

func (s *Store) PurgeExpiredSandboxes(ctx context.Context, now time.Time) (int64, error) {
	nowStr := sandbox.FormatTimestamp(now)
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM sandboxes
		 WHERE state IN (?, ?)
		   AND pod_cleaned = 1
		   AND secret_cleaned = 1
		   AND gateway_auth_cleaned = 1
		   AND cleaned_at IS NOT NULL
		   AND retention_expires_at IS NOT NULL
		   AND retention_expires_at <= ?`,
		sandbox.StateTerminated, sandbox.StateCancelled, nowStr)
	if err != nil {
		return 0, fmt.Errorf("purge expired sandboxes: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}
