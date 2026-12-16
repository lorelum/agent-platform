package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

func (s *Store) PublishRunDefinition(ctx context.Context, owner, id string, d agentrun.Definition) (agentrun.Version, error) {
	v := agentrun.Version{DefinitionID: id, Definition: d, ContentID: d.ContentID()}
	tools, _ := json.Marshal(d.Tools)
	policies, _ := json.Marshal(d.ToolPolicies)
	skills, _ := json.Marshal(d.Skills)
	mcpTools, _ := json.Marshal(d.MCPTools)
	err := s.db.QueryRowContext(ctx, `INSERT INTO agent_run_definitions
  (owner_user_id, definition_id, revision, model, system_instructions, content_id,tools,tool_policies,skills,mcp_tools)
  SELECT ?, ?, COALESCE(MAX(revision), 0)+1, ?, ?, ?, ?, ?, ?, ? FROM agent_run_definitions
  WHERE owner_user_id=? AND definition_id=?
  HAVING NOT EXISTS (SELECT 1 FROM agent_run_definitions WHERE owner_user_id=? AND definition_id=? AND runtime_version<>'')
    AND NOT EXISTS (SELECT 1 FROM custom_agent_profile_deletions WHERE owner_user_id=? AND definition_id=?)
    AND (NOT ? OR COUNT(*)>0)
  RETURNING revision`, owner, id, d.Model, d.SystemInstructions, v.ContentID, string(tools), string(policies), string(skills), string(mcpTools), owner, id, owner, id, owner, id, agentrun.IsOfficialProfileID(id)).Scan(&v.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return agentrun.Version{}, fmt.Errorf("protected or deleted profile cannot be published through the legacy definition API: %w", apperr.ErrConflict)
	}
	if err != nil {
		return agentrun.Version{}, fmt.Errorf("publish Run definition: %w", err)
	}
	return v, nil
}

func (s *Store) AcceptAgentRun(ctx context.Context, owner string, req agentrun.Submission, policyOverrides bool) (agentrun.Receipt, bool, error) {
	return s.acceptConversationRun(ctx, agentrun.Scope{Owner: owner, WorkerID: req.WorkerID, RunCapabilities: agentrun.RunCapabilities{PolicyOverrides: policyOverrides}}, "",
		agentrun.ConversationInput{DefinitionID: req.DefinitionID, MessageID: req.RequestKey, Input: req.Input}, "api", true)
}

func (s *Store) ReplayAgentRun(ctx context.Context, owner string, req agentrun.Submission) (agentrun.Receipt, error) {
	return replayConversationRun(ctx, s.db, agentrun.Scope{Owner: owner, WorkerID: req.WorkerID}, "",
		agentrun.ConversationInput{DefinitionID: req.DefinitionID, MessageID: req.RequestKey, Input: req.Input}, "api")
}

const agentRunSelect = `SELECT r.id,r.conversation_id,r.definition_id,r.worker_id,r.status,COALESCE(r.revision,0),COALESCE(d.content_id,'')`
const agentRunFrom = ` FROM agent_runs r LEFT JOIN agent_run_definitions d
 ON (d.owner_user_id,d.definition_id,d.revision)=(r.owner_user_id,r.definition_id,r.revision)`

// Profile versions are retained even after removal; current assignments are not historical facts.
const historicalProfile = `CASE WHEN EXISTS (
 SELECT 1 FROM agent_run_definitions p
 WHERE p.owner_user_id=r.owner_user_id AND p.definition_id=r.definition_id
 AND p.profile_name<>'' AND (r.revision IS NULL OR p.revision=r.revision)
) THEN r.definition_id ELSE '' END`

func (s *Store) ListAgentRuns(ctx context.Context, owner, worker, cursor string, limit int) (agentrun.RunPage, error) {
	query := `SELECT r.id,r.conversation_id,r.definition_id,r.worker_id,r.status,r.source,r.accepted_at,r.dispatch_at,` +
		historicalProfile + `,CASE WHEN t.rule_id IS NOT NULL THEN 'event' WHEN t.schedule_id IS NOT NULL THEN 'schedule' ELSE '' END
		FROM agent_runs r LEFT JOIN agent_triggers t ON t.run_id=r.id AND t.owner_user_id=r.owner_user_id WHERE r.owner_user_id=?`
	args := []any{owner}
	if worker != "" {
		query += ` AND r.worker_id=?`
		args = append(args, worker)
	}
	if cursor != "" {
		query += ` AND (r.accepted_at,r.id)<(SELECT accepted_at,id FROM agent_runs WHERE owner_user_id=? AND id=?`
		args = append(args, owner, cursor)
		if worker != "" {
			query += ` AND worker_id=?`
			args = append(args, worker)
		}
		query += `)`
	}
	query += ` ORDER BY r.accepted_at DESC,r.id DESC LIMIT ?`
	rows, err := s.db.QueryContext(ctx, query, append(args, limit+1)...)
	if err != nil {
		return agentrun.RunPage{}, mapStorageError("list Agent Runs", err)
	}
	defer rows.Close()
	page := agentrun.RunPage{Items: make([]agentrun.RunHistoryItem, 0, limit)}
	for rows.Next() {
		if len(page.Items) == limit {
			page.NextCursor = page.Items[limit-1].RunID
			break
		}
		var item agentrun.RunHistoryItem
		var accepted int64
		var dispatched sql.NullInt64
		if err := rows.Scan(&item.RunID, &item.ConversationID, &item.DefinitionID, &item.WorkerID, &item.Status,
			&item.Source, &accepted, &dispatched, &item.ProfileID, &item.TriggerKind); err != nil {
			return agentrun.RunPage{}, mapStorageError("scan Agent Run history", err)
		}
		item.AcceptedAt = time.Unix(accepted, 0).UTC()
		item.DispatchAt = runDispatchTime(dispatched)
		if agentrun.IsOfficialProfileID(item.DefinitionID) {
			item.ProfileID = item.DefinitionID
		}
		page.Items = append(page.Items, item)
	}
	return page, rows.Err()
}

func runDispatchTime(value sql.NullInt64) *time.Time {
	if !value.Valid {
		return nil
	}
	stamp := time.Unix(value.Int64, 0).UTC()
	return &stamp
}

func (s *Store) GetAgentRun(ctx context.Context, owner, id string) (agentrun.Run, error) {
	var r agentrun.Run
	var accepted int64
	var dispatched sql.NullInt64
	err := s.db.QueryRowContext(ctx, agentRunSelect+`,r.report,r.failure,r.mode,r.source,r.volume_uid,COALESCE(d.runtime_version,''),r.observed_runtime_version,r.accepted_at,r.dispatch_at,`+historicalProfile+agentRunFrom+` WHERE r.owner_user_id=? AND r.id=?`, owner, id).
		Scan(&r.RunID, &r.ConversationID, &r.DefinitionID, &r.WorkerID, &r.Status, &r.Revision, &r.ContentID, &r.Report, &r.Failure, &r.Mode, &r.Source, &r.VolumeUID, &r.RequiredRuntimeVersion, &r.ObservedRuntimeVersion, &accepted, &dispatched, &r.ProfileID)
	if errors.Is(err, sql.ErrNoRows) {
		return agentrun.Run{}, apperr.ErrNotFound
	}
	if err != nil {
		return agentrun.Run{}, mapStorageError("get Agent Run", err)
	}
	r.AcceptedTime = time.Unix(accepted, 0).UTC()
	r.DispatchTime = runDispatchTime(dispatched)
	if agentrun.IsOfficialProfileID(r.DefinitionID) {
		r.ProfileID = r.DefinitionID
	}
	r.Artifacts = []wire.Artifact{}
	rows, err := s.db.QueryContext(ctx, `SELECT artifact_id,name,size,sha256 FROM agent_run_artifacts WHERE run_id=? ORDER BY artifact_id`, id)
	if err != nil {
		return r, fmt.Errorf("read Run artifact index: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var a wire.Artifact
		if err := rows.Scan(&a.ID, &a.Name, &a.Size, &a.SHA256); err != nil {
			return r, fmt.Errorf("scan Run artifact: %w", err)
		}
		r.Artifacts = append(r.Artifacts, a)
	}
	return r, rows.Err()
}

func (s *Store) PendingAgentRuns(ctx context.Context) ([]agentrun.Job, error) {
	rows, err := s.db.QueryContext(ctx, agentRunSelect+`,r.owner_user_id,r.input,r.pod_uid,r.accepted_at,COALESCE(r.dispatch_at,0),
  r.previous_run_id,r.worker_cursor,r.mode,r.volume_uid,r.cancel_confirmed,COALESCE(d.runtime_version,''),r.observed_runtime_version,
  COALESCE((SELECT json_extract(t.receipt,'$.requiresReport') FROM agent_triggers t WHERE t.run_id=r.id),0)`+agentRunFrom+`
  WHERE r.status IN ('accepted','dispatching','running')
  AND NOT EXISTS (SELECT 1 FROM agent_run_releases x WHERE x.worker_id=r.worker_id) ORDER BY r.accepted_at,r.id`)
	if err != nil {
		return nil, fmt.Errorf("list pending Agent Runs: %w", err)
	}
	defer rows.Close()
	var jobs []agentrun.Job
	for rows.Next() {
		var j agentrun.Job
		var accepted, dispatch int64
		if err := rows.Scan(&j.RunID, &j.ConversationID, &j.DefinitionID, &j.WorkerID, &j.Status, &j.Revision, &j.ContentID,
			&j.Owner, &j.Input, &j.PodUID, &accepted, &dispatch, &j.PreviousRunID, &j.WorkerCursor, &j.Mode, &j.VolumeUID, &j.CancelConfirmed,
			&j.RequiredRuntimeVersion, &j.ObservedRuntimeVersion, &j.RequiresReport); err != nil {
			return nil, fmt.Errorf("scan pending Agent Run: %w", err)
		}
		j.AcceptedAt, j.DispatchAt = time.Unix(accepted, 0), time.Unix(dispatch, 0)
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

func (s *Store) BindAgentRun(ctx context.Context, j agentrun.Job, podUID string) (agentrun.Version, bool, error) {
	// Start with the write to serialize revision selection against publication.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return agentrun.Version{}, false, fmt.Errorf("begin Agent Run binding: %w", err)
	}
	defer tx.Rollback()
	v := agentrun.Version{DefinitionID: j.DefinitionID}
	err = tx.QueryRowContext(ctx, `UPDATE agent_runs SET status='dispatching',pod_uid=?,dispatch_at=unixepoch(),
  revision=(SELECT MAX(revision) FROM agent_run_definitions WHERE owner_user_id=agent_runs.owner_user_id AND definition_id=agent_runs.definition_id)
  WHERE id=? AND status='accepted' AND EXISTS
  (SELECT 1 FROM containers WHERE containers.id=agent_runs.worker_id AND containers.owner_user_id=agent_runs.owner_user_id AND containers.status='running' AND containers.custom_enabled=1)
  AND EXISTS (SELECT 1 FROM custom_agent_assignments a WHERE a.worker_id=agent_runs.worker_id AND a.definition_id=agent_runs.definition_id)
  AND EXISTS (SELECT 1 FROM accounts WHERE id=agent_runs.owner_user_id AND enabled=1)
  RETURNING revision`, podUID, j.RunID).Scan(&v.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		var revoked bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS (
		  SELECT 1 FROM agent_runs r JOIN containers c ON c.id=r.worker_id AND c.owner_user_id=r.owner_user_id
		  WHERE r.id=? AND r.status='accepted' AND (c.custom_enabled=0 OR NOT EXISTS
		    (SELECT 1 FROM custom_agent_assignments a WHERE a.worker_id=r.worker_id AND a.definition_id=r.definition_id)))`, j.RunID).Scan(&revoked)
		if err != nil {
			return agentrun.Version{}, false, fmt.Errorf("read unbound Run admission: %w", err)
		}
		if revoked {
			return agentrun.Version{}, false, agentrun.ErrCustomAdmissionRevoked
		}
		return agentrun.Version{}, false, nil
	}
	if err != nil {
		return agentrun.Version{}, false, fmt.Errorf("bind Agent Run revision: %w", err)
	}
	var tools, nativeTools, policies, skills, mcpTools []byte
	err = tx.QueryRowContext(ctx, `SELECT model,system_instructions,content_id,tools,native_tools,tool_policies,skills,mcp_tools,runtime_version,thinking_level FROM agent_run_definitions
  WHERE owner_user_id=? AND definition_id=? AND revision=?`, j.Owner, j.DefinitionID, v.Revision).
		Scan(&v.Model, &v.SystemInstructions, &v.ContentID, &tools, &nativeTools, &policies, &skills, &mcpTools, &v.RuntimeVersion, &v.ThinkingLevel)
	if err != nil {
		return agentrun.Version{}, false, fmt.Errorf("load bound Run definition: %w", err)
	}
	if err := json.Unmarshal(tools, &v.Tools); err != nil {
		return v, false, fmt.Errorf("decode bound tool names: %w", err)
	}
	if err := json.Unmarshal(nativeTools, &v.NativeTools); err != nil {
		return v, false, fmt.Errorf("decode bound native tools: %w", err)
	}
	if err := json.Unmarshal(policies, &v.ToolPolicies); err != nil {
		return v, false, fmt.Errorf("decode bound tool policies: %w", err)
	}
	if err := json.Unmarshal(skills, &v.Skills); err != nil {
		return v, false, fmt.Errorf("decode bound skills: %w", err)
	}
	if err := json.Unmarshal(mcpTools, &v.MCPTools); err != nil {
		return v, false, fmt.Errorf("decode bound MCP tools: %w", err)
	}
	needsVolume := v.NeedsReportVolume(j.Mode)
	if v.RuntimeVersion != "" || needsVolume && j.VolumeUID != "" {
		observed := ""
		if v.RuntimeVersion != "" {
			observed = j.ObservedRuntimeVersion
		}
		if !needsVolume {
			j.VolumeUID = ""
		}
		if _, err := tx.ExecContext(ctx, `UPDATE agent_runs SET volume_uid=?,observed_runtime_version=? WHERE id=?`, j.VolumeUID, observed, j.RunID); err != nil {
			return v, false, fmt.Errorf("bind report volume and runtime observation: %w", err)
		}
	}
	if err := appendConversationEvents(ctx, tx, j.ConversationID, runEvent(j.RunID, agentrun.Dispatching, v.Revision)); err != nil {
		return agentrun.Version{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return agentrun.Version{}, false, fmt.Errorf("commit Agent Run binding: %w", err)
	}
	return v, true, nil
}

func (s *Store) RecordAgentRun(ctx context.Context, j agentrun.Job, status, report, failure string) error {
	_, err := s.RecordRunObservation(ctx, j, status, report, failure, nil)
	return err
}

func (s *Store) RecordRunObservation(ctx context.Context, j agentrun.Job, status, report, failure string, events []wire.Event, artifacts ...wire.Artifact) (bool, error) {
	if status == j.Status && len(events) == 0 && len(artifacts) == 0 {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin Run observation: %w", err)
	}
	defer tx.Rollback()
	cursor := j.WorkerCursor + int64(len(events))
	// A timed-out observation without Worker evidence can only commit against
	// the cancel evidence visible when scheduled. A later poll can still time out.
	res, err := tx.ExecContext(ctx, `UPDATE agent_runs SET status=?,report=?,failure=?,worker_cursor=?
		WHERE id=? AND status=? AND worker_cursor=? AND (? NOT IN (?,?) OR cancel_confirmed=?) AND (? OR NOT EXISTS
		  (SELECT 1 FROM agent_run_releases WHERE worker_id=agent_runs.worker_id))`,
		status, report, failure, cursor, j.RunID, j.Status, j.WorkerCursor,
		failure, agentrun.FailureClaimUnconfirmed, agentrun.FailureObservationUnavailable, j.CancelConfirmed, j.Draining)
	if err != nil {
		return false, fmt.Errorf("record Agent Run observation: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if err := indexRunArtifacts(ctx, tx, j.RunID, artifacts); err != nil {
		return false, err
	}
	// Older Workers report only the final text. It is the only historical
	// assistant item we can prove for those Runs.
	if status == agentrun.Succeeded && cursor == 0 && report != "" {
		events = append(events, wire.Event{RunID: j.RunID, Type: "assistant", ID: j.RunID + ":report", Text: &report})
	}
	if status != j.Status {
		event := runEvent(j.RunID, status, j.Revision)
		switch failure {
		case agentrun.FailureRunCommandsUnavailable, wire.RunCommandInvalid, wire.RunCommandNotSelected,
			agentrun.FailurePolicyOverridesUnavailable, agentrun.FailureSkillDirsUnavailable, wire.ReportApprovalRequiredBeforePrompt,
			wire.UnsupportedTransport, wire.MCPSourceUnavailable, wire.MCPSourceInvalid, wire.MCPToolNotSelected, wire.MCPPolicyDenied,
			wire.MCPApprovalDenied, wire.MCPConnectionFailed, wire.MCPToolUnavailable, wire.MCPCallFailed,
			wire.MCPEventUnavailable, wire.MCPResultUnknown, wire.MCPSummaryUnavailable:
			event.Text = &failure
		}
		events = append(events, event)
	}
	if err := appendConversationEvents(ctx, tx, j.ConversationID, events...); err != nil {
		return false, err
	}
	err = tx.Commit()
	return err == nil, err
}

func (s *Store) RecordRunArtifacts(ctx context.Context, owner, id, volumeUID string, artifacts []wire.Artifact) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin artifact recovery: %w", err)
	}
	defer tx.Rollback()
	var runID string
	err = tx.QueryRowContext(ctx, `SELECT id FROM agent_runs WHERE id=? AND owner_user_id=? AND volume_uid=? AND volume_uid<>''`, id, owner, volumeUID).Scan(&runID)
	if errors.Is(err, sql.ErrNoRows) {
		return apperr.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("authorize artifact recovery: %w", err)
	}
	if err := indexRunArtifacts(ctx, tx, runID, artifacts); err != nil {
		return err
	}
	return tx.Commit()
}

func indexRunArtifacts(ctx context.Context, tx *sql.Tx, id string, artifacts []wire.Artifact) error {
	for _, a := range artifacts {
		result, err := tx.ExecContext(ctx, `INSERT INTO agent_run_artifacts (run_id,artifact_id,name,size,sha256)
			VALUES (?,?,?,?,?) ON CONFLICT(run_id,artifact_id) DO UPDATE SET name=excluded.name
			WHERE name=excluded.name AND size=excluded.size AND sha256=excluded.sha256`, id, a.ID, a.Name, a.Size, a.SHA256)
		if err != nil {
			return fmt.Errorf("index Run artifact: %w", err)
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return fmt.Errorf("Run artifact identity differs: %w", errors.Join(err, apperr.ErrConflict))
		}
	}
	return nil
}
