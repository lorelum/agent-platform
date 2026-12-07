package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lorelum/agent-platform/internal/agentrun"
	"github.com/lorelum/agent-platform/internal/apperr"
)

func (s *Store) PublishRunDefinition(ctx context.Context, owner, id string, d agentrun.Definition) (agentrun.Version, error) {
	v := agentrun.Version{DefinitionID: id, Definition: d, ContentID: d.ContentID()}
	err := s.db.QueryRowContext(ctx, `INSERT INTO agent_run_definitions
  (owner_user_id, definition_id, revision, model, system_instructions, content_id)
  SELECT ?, ?, COALESCE(MAX(revision), 0)+1, ?, ?, ? FROM agent_run_definitions
  WHERE owner_user_id=? AND definition_id=? RETURNING revision`, owner, id, d.Model, d.SystemInstructions, v.ContentID, owner, id).Scan(&v.Revision)
	if err != nil {
		return agentrun.Version{}, fmt.Errorf("publish Run definition: %w", err)
	}
	return v, nil
}

func (s *Store) AcceptAgentRun(ctx context.Context, owner string, req agentrun.Submission) (agentrun.Receipt, error) {
	var receipt agentrun.Receipt
	// The owner check and insert share a statement. Replays remain readable after Worker removal.
	err := s.db.QueryRowContext(ctx, `INSERT INTO agent_runs (id,conversation_id,owner_user_id,request_key,worker_id,definition_id,input)
  SELECT ?, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM containers WHERE id=? AND owner_user_id=?)
  AND EXISTS (SELECT 1 FROM agent_run_definitions WHERE owner_user_id=? AND definition_id=?)
  ON CONFLICT (owner_user_id, request_key) DO NOTHING RETURNING conversation_id,id`,
		uuid.NewString(), uuid.NewString(), owner, req.RequestKey, req.WorkerID, req.DefinitionID, req.Input,
		req.WorkerID, owner, owner, req.DefinitionID).Scan(&receipt.ConversationID, &receipt.RunID)
	if err == nil {
		return receipt, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return receipt, fmt.Errorf("accept Agent Run: %w", err)
	}
	return s.ReplayAgentRun(ctx, owner, req)
}

func (s *Store) ReplayAgentRun(ctx context.Context, owner string, req agentrun.Submission) (agentrun.Receipt, error) {
	var receipt agentrun.Receipt
	var previous agentrun.Submission
	err := s.db.QueryRowContext(ctx, `SELECT conversation_id,id,worker_id,definition_id,input FROM agent_runs WHERE owner_user_id=? AND request_key=?`, owner, req.RequestKey).
		Scan(&receipt.ConversationID, &receipt.RunID, &previous.WorkerID, &previous.DefinitionID, &previous.Input)
	if errors.Is(err, sql.ErrNoRows) {
		return agentrun.Receipt{}, apperr.ErrNotFound
	}
	if err != nil {
		return agentrun.Receipt{}, mapStorageError("find accepted Agent Run", err)
	}
	if req.WorkerID != previous.WorkerID || req.DefinitionID != previous.DefinitionID || req.Input != previous.Input {
		return agentrun.Receipt{}, fmt.Errorf("requestKey already used with a different submission: %w", apperr.ErrConflict)
	}
	return receipt, nil
}

const agentRunSelect = `SELECT r.id,r.conversation_id,r.definition_id,r.worker_id,r.status,COALESCE(r.revision,0),COALESCE(d.content_id,'')`
const agentRunFrom = ` FROM agent_runs r LEFT JOIN agent_run_definitions d
 ON (d.owner_user_id,d.definition_id,d.revision)=(r.owner_user_id,r.definition_id,r.revision)`

func (s *Store) GetAgentRun(ctx context.Context, owner, id string) (agentrun.Run, error) {
	var r agentrun.Run
	err := s.db.QueryRowContext(ctx, agentRunSelect+`,r.report,r.failure`+agentRunFrom+` WHERE r.owner_user_id=? AND r.id=?`, owner, id).
		Scan(&r.RunID, &r.ConversationID, &r.DefinitionID, &r.WorkerID, &r.Status, &r.Revision, &r.ContentID, &r.Report, &r.Failure)
	if errors.Is(err, sql.ErrNoRows) {
		return agentrun.Run{}, apperr.ErrNotFound
	}
	if err != nil {
		return agentrun.Run{}, mapStorageError("get Agent Run", err)
	}
	return r, nil
}

func (s *Store) PendingAgentRuns(ctx context.Context) ([]agentrun.Job, error) {
	rows, err := s.db.QueryContext(ctx, agentRunSelect+`,r.owner_user_id,r.input,r.pod_uid,r.accepted_at,COALESCE(r.dispatch_at,0)`+agentRunFrom+`
  WHERE r.status IN ('accepted','dispatching','running') ORDER BY r.accepted_at,r.id`)
	if err != nil {
		return nil, fmt.Errorf("list pending Agent Runs: %w", err)
	}
	defer rows.Close()
	var jobs []agentrun.Job
	for rows.Next() {
		var j agentrun.Job
		var accepted, dispatch int64
		if err := rows.Scan(&j.RunID, &j.ConversationID, &j.DefinitionID, &j.WorkerID, &j.Status, &j.Revision, &j.ContentID,
			&j.Owner, &j.Input, &j.PodUID, &accepted, &dispatch); err != nil {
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
  (SELECT 1 FROM containers WHERE containers.id=agent_runs.worker_id AND containers.owner_user_id=agent_runs.owner_user_id AND containers.status='running')
  AND EXISTS (SELECT 1 FROM accounts WHERE id=agent_runs.owner_user_id AND enabled=1)
  RETURNING revision`, podUID, j.RunID).Scan(&v.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return agentrun.Version{}, false, nil
	}
	if err != nil {
		return agentrun.Version{}, false, fmt.Errorf("bind Agent Run revision: %w", err)
	}
	err = tx.QueryRowContext(ctx, `SELECT model,system_instructions,content_id FROM agent_run_definitions
  WHERE owner_user_id=? AND definition_id=? AND revision=?`, j.Owner, j.DefinitionID, v.Revision).
		Scan(&v.Model, &v.SystemInstructions, &v.ContentID)
	if err != nil {
		return agentrun.Version{}, false, fmt.Errorf("load bound Run definition: %w", err)
	}
	v.Tools = []string{}
	if err := tx.Commit(); err != nil {
		return agentrun.Version{}, false, fmt.Errorf("commit Agent Run binding: %w", err)
	}
	return v, true, nil
}

func (s *Store) RecordAgentRun(ctx context.Context, j agentrun.Job, status, report, failure string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE agent_runs SET status=?,report=?,failure=? WHERE id=? AND status=?`,
		status, report, failure, j.RunID, j.Status); err != nil {
		return fmt.Errorf("record Agent Run observation: %w", err)
	}
	return nil
}
