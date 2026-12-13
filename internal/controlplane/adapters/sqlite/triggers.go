package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
)

const ruleColumns = `id,owner_user_id,worker_id,definition_id,enabled,requires_report,source,event_type,input_template`
const scheduleColumns = `id,owner_user_id,worker_id,definition_id,enabled,requires_report,input,cron,timezone,version,next_due`
const triggerTargetExists = `EXISTS (SELECT 1` + assignedDefinitionFrom + ` AND w.id=? AND w.owner_user_id=? AND d.definition_id=?
	AND (NOT ? OR ` + reportPolicyAvailable + `))`

const reportPolicyAvailable = `((d.runtime_version='` + customruntime.LegacyVersion + `' AND '` + customruntime.ReportPolicy + `'='allow')
	OR (d.runtime_version<>'` + customruntime.LegacyVersion + `' AND COALESCE(json_extract(d.tool_policies,'$.save_report'),'')='allow'
		AND EXISTS (SELECT 1 FROM json_each(d.tools) WHERE value='save_report')))`

type triggerScanner interface{ Scan(...any) error }

func scanRule(row triggerScanner) (string, agentrun.EventRule, error) {
	var owner string
	var r agentrun.EventRule
	err := row.Scan(&r.ID, &owner, &r.WorkerID, &r.DefinitionID, &r.Enabled, &r.RequiresReport, &r.Source, &r.EventType, &r.InputTemplate)
	if err == nil {
		r.SecretRef = agentrun.WebhookSecretName(r.ID)
		return owner, r, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", r, apperr.ErrNotFound
	}
	return "", r, mapStorageError("read event rule", err)
}

func scanSchedule(row triggerScanner) (agentrun.Schedule, error) {
	var r agentrun.Schedule
	var due sql.NullInt64
	err := row.Scan(&r.ID, &r.Owner, &r.WorkerID, &r.DefinitionID, &r.Enabled, &r.RequiresReport, &r.Input, &r.Cron, &r.Timezone, &r.Version, &due)
	if errors.Is(err, sql.ErrNoRows) {
		return r, apperr.ErrNotFound
	}
	if err != nil {
		return r, mapStorageError("read schedule", err)
	}
	if due.Valid {
		t := time.Unix(due.Int64, 0).UTC()
		r.NextDue = &t
	}
	return r, nil
}

func (s *Store) SaveEventRule(ctx context.Context, owner, id string, r agentrun.EventRule) (agentrun.EventRule, error) {
	var row *sql.Row
	if id == "" {
		row = s.db.QueryRowContext(ctx, `INSERT INTO agent_event_rules (`+ruleColumns+`)
		SELECT ?,?,?,?,?,?,?,?,? WHERE `+triggerTargetExists+` RETURNING `+ruleColumns,
			uuid.NewString(), owner, r.WorkerID, r.DefinitionID, r.Enabled, r.RequiresReport, r.Source, r.EventType, r.InputTemplate,
			r.WorkerID, owner, r.DefinitionID, r.Enabled && r.RequiresReport)
	} else {
		row = s.db.QueryRowContext(ctx, `UPDATE agent_event_rules SET worker_id=?,definition_id=?,enabled=?,requires_report=?,event_type=?,input_template=?
		WHERE id=? AND owner_user_id=? AND source=? AND ((NOT ? AND worker_id=? AND definition_id=?) OR `+triggerTargetExists+`) RETURNING `+ruleColumns,
			r.WorkerID, r.DefinitionID, r.Enabled, r.RequiresReport, r.EventType, r.InputTemplate, id, owner, r.Source,
			r.Enabled, r.WorkerID, r.DefinitionID, r.WorkerID, owner, r.DefinitionID, r.Enabled && r.RequiresReport)
	}
	_, result, err := scanRule(row)
	if id != "" && errors.Is(err, apperr.ErrNotFound) {
		var source string
		readErr := s.db.QueryRowContext(ctx, `SELECT source FROM agent_event_rules WHERE id=? AND owner_user_id=?`, id, owner).Scan(&source)
		switch {
		case readErr == nil && source != r.Source:
			return result, fmt.Errorf("event rule source is immutable; create a new rule for a different source: %w", apperr.ErrConflict)
		case readErr != nil && !errors.Is(readErr, sql.ErrNoRows):
			return result, fmt.Errorf("read event rule source: %w", readErr)
		}
	}
	return result, err
}

func (s *Store) EventRule(ctx context.Context, id string) (string, agentrun.EventRule, error) {
	return scanRule(s.db.QueryRowContext(ctx, `SELECT `+ruleColumns+` FROM agent_event_rules WHERE id=?`, id))
}

func (s *Store) EventRules(ctx context.Context, owner string) ([]agentrun.EventRule, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+ruleColumns+` FROM agent_event_rules WHERE owner_user_id=? ORDER BY id`, owner)
	if err != nil {
		return nil, fmt.Errorf("list event rules: %w", err)
	}
	defer rows.Close()
	out := []agentrun.EventRule{}
	for rows.Next() {
		_, r, err := scanRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) SaveSchedule(ctx context.Context, owner, id string, r agentrun.Schedule) (agentrun.Schedule, error) {
	var due any
	if r.NextDue != nil {
		due = r.NextDue.Unix()
	}
	if id == "" {
		return scanSchedule(s.db.QueryRowContext(ctx, `INSERT INTO agent_schedules (id,owner_user_id,worker_id,definition_id,enabled,requires_report,input,cron,timezone,next_due)
		SELECT ?,?,?,?,?,?,?,?,?,? WHERE `+triggerTargetExists+` RETURNING `+scheduleColumns,
			uuid.NewString(), owner, r.WorkerID, r.DefinitionID, r.Enabled, r.RequiresReport, r.Input, r.Cron, r.Timezone, due,
			r.WorkerID, owner, r.DefinitionID, r.Enabled && r.RequiresReport))
	}
	return scanSchedule(s.db.QueryRowContext(ctx, `UPDATE agent_schedules
		SET worker_id=?,definition_id=?,enabled=?,requires_report=?,input=?,cron=?,timezone=?,version=version+1,
		    next_due=CASE WHEN enabled AND ? AND cron=? AND timezone=? THEN next_due ELSE ? END
		WHERE id=? AND owner_user_id=? AND ((NOT ? AND worker_id=? AND definition_id=?) OR `+triggerTargetExists+`) RETURNING `+scheduleColumns,
		r.WorkerID, r.DefinitionID, r.Enabled, r.RequiresReport, r.Input, r.Cron, r.Timezone, r.Enabled, r.Cron, r.Timezone, due,
		id, owner, r.Enabled, r.WorkerID, r.DefinitionID, r.WorkerID, owner, r.DefinitionID, r.Enabled && r.RequiresReport))
}

func (s *Store) Schedule(ctx context.Context, owner, id string) (agentrun.Schedule, error) {
	return scanSchedule(s.db.QueryRowContext(ctx, `SELECT `+scheduleColumns+` FROM agent_schedules WHERE owner_user_id=? AND id=?`, owner, id))
}

func (s *Store) Schedules(ctx context.Context, owner string) ([]agentrun.Schedule, error) {
	return s.listSchedules(ctx, `SELECT `+scheduleColumns+` FROM agent_schedules WHERE owner_user_id=? ORDER BY id`, owner)
}

func (s *Store) NextSchedules(ctx context.Context) ([]agentrun.Schedule, error) {
	return s.listSchedules(ctx, `SELECT `+scheduleColumns+` FROM agent_schedules WHERE enabled=1 ORDER BY next_due,id LIMIT 32`)
}

func (s *Store) listSchedules(ctx context.Context, query string, args ...any) ([]agentrun.Schedule, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list schedules: %w", err)
	}
	defer rows.Close()
	out := []agentrun.Schedule{}
	for rows.Next() {
		r, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

type triggerPolicyEvidence struct {
	worker    string
	supported bool
}

type triggerProbeRequired struct{ worker string }

func (triggerProbeRequired) Error() string {
	return "trigger requires authenticated Worker policy evidence"
}

func (s *Store) AcceptWebhook(ctx context.Context, owner string, r agentrun.EventRule, eventID, digest string, body []byte, dispatch bool, probe agentrun.TriggerPolicyProbe) (agentrun.Trigger, bool, error) {
	var evidence triggerPolicyEvidence
	for {
		t, fresh, err := s.acceptWebhook(ctx, owner, r, eventID, digest, body, dispatch, evidence)
		var required triggerProbeRequired
		if !errors.As(err, &required) {
			return t, fresh, err
		}
		evidence = triggerPolicyEvidence{worker: required.worker,
			supported: probe != nil && probe(ctx, agentrun.Scope{Owner: owner, WorkerID: required.worker})}
	}
}

func (s *Store) acceptWebhook(ctx context.Context, owner string, r agentrun.EventRule, eventID, digest string, body []byte, dispatch bool, evidence triggerPolicyEvidence) (agentrun.Trigger, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return agentrun.Trigger{}, false, fmt.Errorf("begin webhook intake: %w", err)
	}
	defer tx.Rollback()
	// Take the write lock before checking replay, current configuration, or release.
	_, r, err = scanRule(tx.QueryRowContext(ctx, `UPDATE agent_event_rules SET id=id WHERE id=? AND owner_user_id=? RETURNING `+ruleColumns, r.ID, owner))
	if err != nil {
		return agentrun.Trigger{}, false, err
	}
	var persisted []byte
	var previousDigest string
	err = tx.QueryRowContext(ctx, `SELECT receipt,payload_sha256 FROM agent_triggers WHERE owner_user_id=? AND rule_id=? AND source=? AND event_id=?`, owner, r.ID, r.Source, eventID).Scan(&persisted, &previousDigest)
	if err == nil {
		if digest != previousDigest {
			return agentrun.Trigger{}, false, apperr.ErrConflict
		}
		prior, err := decodeTrigger(persisted)
		return prior, false, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return agentrun.Trigger{}, false, fmt.Errorf("look up webhook replay: %w", err)
	}
	t := newTrigger(r.TriggerTarget)
	t.RuleID, t.Source, t.EventID = r.ID, r.Source, eventID
	if !r.Enabled {
		t.Status, t.Reason = "not_dispatched", "rule_disabled"
	} else {
		input, err := agentrun.RenderEvent(r, body)
		if err != nil {
			return t, false, err
		}
		if err := acceptTriggeredRun(ctx, tx, owner, &t, input, dispatch, evidence); err != nil {
			return t, false, err
		}
	}
	if err := insertTrigger(ctx, tx, owner, t, digest); err != nil {
		return t, false, err
	}
	if err := tx.Commit(); err != nil {
		return t, false, fmt.Errorf("commit webhook intake: %w", err)
	}
	return t, true, nil
}

func (s *Store) AcceptSchedule(ctx context.Context, r agentrun.Schedule, due time.Time, missedUntil *time.Time, next time.Time, probe agentrun.TriggerPolicyProbe) (bool, error) {
	changed, err := s.acceptSchedule(ctx, r, due, missedUntil, next, triggerPolicyEvidence{})
	var required triggerProbeRequired
	if !errors.As(err, &required) {
		return changed, err
	}
	// The first transaction rolled back, including its attempted schedule advance.
	// The retry rechecks the schedule version and occurrence before writing anything.
	evidence := triggerPolicyEvidence{worker: required.worker,
		supported: probe != nil && probe(ctx, agentrun.Scope{Owner: r.Owner, WorkerID: required.worker})}
	return s.acceptSchedule(ctx, r, due, missedUntil, next, evidence)
}

func (s *Store) acceptSchedule(ctx context.Context, r agentrun.Schedule, due time.Time, missedUntil *time.Time, next time.Time, evidence triggerPolicyEvidence) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin scheduled intake: %w", err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE agent_schedules SET next_due=? WHERE id=? AND version=? AND enabled=1 AND next_due=?`, next.Unix(), r.ID, r.Version, due.Unix())
	if err != nil {
		return false, fmt.Errorf("advance schedule: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	t := newTrigger(r.TriggerTarget)
	t.ScheduleID, t.Source, t.Timezone = r.ID, "schedule", r.Timezone
	t.ScheduledAt, t.MissedUntil = &due, missedUntil
	if missedUntil != nil {
		t.Status, t.Reason = "not_dispatched", "missed_while_offline"
	} else if err := acceptTriggeredRun(ctx, tx, r.Owner, &t, r.Input, true, evidence); err != nil {
		return false, err
	}
	if err := insertTrigger(ctx, tx, r.Owner, t, ""); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit scheduled intake: %w", err)
	}
	return t.RunID != "", nil
}

func newTrigger(target agentrun.TriggerTarget) agentrun.Trigger {
	return agentrun.Trigger{ID: uuid.NewString(), WorkerID: target.WorkerID, DefinitionID: target.DefinitionID,
		RequiresReport: target.RequiresReport, RecordedAt: time.Now().UTC()}
}

func acceptTriggeredRun(ctx context.Context, tx *sql.Tx, owner string, t *agentrun.Trigger, input string, dispatch bool, evidence triggerPolicyEvidence) error {
	hash := sha256.Sum256([]byte(input))
	t.InputSHA256 = hex.EncodeToString(hash[:])
	t.Status = "not_dispatched"
	if input == "/compact" {
		t.Reason = agentrun.TriggerCompactionWithoutHistory
		return nil
	}
	var status string
	var requiresOverrides bool
	err := tx.QueryRowContext(ctx, `SELECT CASE WHEN a.enabled=0 THEN 'account_disabled' WHEN c.id IS NULL THEN 'worker_unavailable'
		WHEN c.status='released' THEN 'worker_released' WHEN c.status<>'running' THEN 'worker_unavailable'
		WHEN c.custom_enabled=0 THEN 'custom_runtime_disabled'
		WHEN d.definition_id IS NULL THEN 'definition_unavailable'
		WHEN assignment.worker_id IS NULL THEN 'profile_not_assigned'
		WHEN :requiresReport AND NOT `+reportPolicyAvailable+` THEN 'report_policy_unavailable' ELSE '' END
		,COALESCE((`+definitionRequiresPolicyOverrides+`),0)
		FROM accounts a LEFT JOIN containers c ON c.id=:worker AND c.owner_user_id=a.id
		LEFT JOIN agent_run_definitions d ON d.owner_user_id=a.id AND d.definition_id=:definition
			AND d.revision=(SELECT MAX(revision) FROM agent_run_definitions WHERE owner_user_id=a.id AND definition_id=d.definition_id)
		LEFT JOIN custom_agent_assignments assignment ON assignment.worker_id=c.id AND assignment.definition_id=d.definition_id
		WHERE a.id=:owner`, policyOverrideArgs(sql.Named("requiresReport", t.RequiresReport),
		sql.Named("worker", t.WorkerID), sql.Named("definition", t.DefinitionID), sql.Named("owner", owner))...).Scan(&status, &requiresOverrides)
	if err != nil {
		return fmt.Errorf("check trigger target: %w", err)
	}
	if status != "" {
		t.Reason = status
		return nil
	}
	if !dispatch {
		t.Reason = "dispatch_unavailable"
		return nil
	}
	if requiresOverrides {
		if evidence.worker != t.WorkerID {
			return triggerProbeRequired{worker: t.WorkerID}
		}
		if !evidence.supported {
			t.Reason = agentrun.FailurePolicyOverridesUnavailable
			return nil
		}
	}
	r, fresh, err := acceptConversationRunTx(ctx, tx, agentrun.Scope{Owner: owner, WorkerID: t.WorkerID, RunCapabilities: agentrun.RunCapabilities{PolicyOverrides: evidence.supported}}, "",
		agentrun.ConversationInput{DefinitionID: t.DefinitionID, MessageID: t.ID, Input: input}, "trigger", true)
	if err != nil || !fresh {
		return fmt.Errorf("create triggered Run: %w", errors.Join(err, apperr.ErrConflict))
	}
	t.Status, t.ConversationID, t.RunID = "accepted", r.ConversationID, r.RunID
	return nil
}

func insertTrigger(ctx context.Context, tx *sql.Tx, owner string, t agentrun.Trigger, digest string) error {
	body, err := json.Marshal(t)
	if err != nil {
		return fmt.Errorf("encode trigger receipt: %w", err)
	}
	var due any
	if t.ScheduledAt != nil {
		due = t.ScheduledAt.Unix()
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO agent_triggers (owner_user_id,rule_id,schedule_id,source,event_id,scheduled_at,payload_sha256,run_id,receipt)
		VALUES (?,NULLIF(?,''),NULLIF(?,''),?,NULLIF(?,''),?,NULLIF(?,''),NULLIF(?,''),?)`, owner, t.RuleID, t.ScheduleID, t.Source, t.EventID, due, digest, t.RunID, string(body))
	if err != nil {
		return fmt.Errorf("save trigger receipt: %w", err)
	}
	return nil
}

func decodeTrigger(raw []byte) (agentrun.Trigger, error) {
	var t agentrun.Trigger
	if err := json.Unmarshal(raw, &t); err != nil {
		return t, fmt.Errorf("decode trigger receipt: %w", err)
	}
	return t, nil
}

func (s *Store) Triggers(ctx context.Context, owner, ruleID, scheduleID string, before int64) (agentrun.TriggerPage, error) {
	config, key, id := "agent_event_rules", "rule_id", ruleID
	if ruleID == "" {
		config, key, id = "agent_schedules", "schedule_id", scheduleID
	}
	var allowed bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+config+` WHERE owner_user_id=? AND id=?)`, owner, id).Scan(&allowed); err != nil {
		return agentrun.TriggerPage{}, fmt.Errorf("check trigger history ownership: %w", err)
	}
	if !allowed {
		return agentrun.TriggerPage{}, apperr.ErrNotFound
	}
	const pageSize = 32
	rows, err := s.db.QueryContext(ctx, `SELECT seq,receipt FROM agent_triggers WHERE owner_user_id=? AND `+key+`=? AND (?=0 OR seq<?) ORDER BY seq DESC LIMIT ?`, owner, id, before, before, pageSize+1)
	if err != nil {
		return agentrun.TriggerPage{}, fmt.Errorf("list trigger history: %w", err)
	}
	defer rows.Close()
	p := agentrun.TriggerPage{Triggers: []agentrun.Trigger{}}
	var last int64
	for rows.Next() {
		if len(p.Triggers) == pageSize {
			p.Next = last
			break
		}
		var raw []byte
		if err := rows.Scan(&last, &raw); err != nil {
			return p, fmt.Errorf("scan trigger page: %w", err)
		}
		t, err := decodeTrigger(raw)
		if err != nil {
			return p, err
		}
		p.Triggers = append(p.Triggers, t)
	}
	return p, rows.Err()
}

func (s *Store) RunTrigger(ctx context.Context, owner, runID string) (*agentrun.Trigger, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT receipt FROM agent_triggers WHERE owner_user_id=? AND run_id=?`, owner, runID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load Run trigger receipt: %w", err)
	}
	t, err := decodeTrigger(raw)
	return &t, err
}
