package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
)

func (s *Store) releaseWorker(ctx context.Context, id string, disabled bool, podUID []string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin Worker release: %w", err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE containers SET
		disabled_release=CASE WHEN NOT ? THEN 0 WHEN status='running' THEN 1 ELSE disabled_release END,
		status='released',failure_reason=NULL,updated_at=datetime('now') WHERE id=? AND status IN ('running','failed')`, disabled, id)
	if err != nil {
		return false, fmt.Errorf("accept Worker release: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	var current string
	if len(podUID) != 0 {
		current = podUID[0]
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO agent_run_releases(worker_id,pod_uid)
		SELECT ?, COALESCE(NULLIF(?,''), (SELECT pod_uid FROM agent_runs WHERE worker_id=? AND status IN ('dispatching','running')
			ORDER BY dispatch_at DESC,rowid DESC LIMIT 1),'')
		WHERE ?<>'' OR EXISTS(SELECT 1 FROM agent_runs WHERE worker_id=? AND status IN ('dispatching','running'))`, id, current, id, current, id); err != nil {
		return false, fmt.Errorf("record Worker drain intent: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `UPDATE agent_runs SET status='cancelled',failure='release' WHERE worker_id=? AND status='accepted'
		RETURNING id,conversation_id`, id)
	if err != nil {
		return false, fmt.Errorf("cancel undispatched Runs: %w", err)
	}
	unbound := []agentrun.Receipt{}
	for rows.Next() {
		var r agentrun.Receipt
		if err := rows.Scan(&r.RunID, &r.ConversationID); err != nil {
			rows.Close()
			return false, fmt.Errorf("scan undispatched Run: %w", err)
		}
		unbound = append(unbound, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, fmt.Errorf("close cancelled Runs: %w", err)
	}
	for _, r := range unbound {
		if err := appendConversationEvents(ctx, tx, r.ConversationID, runEvent(r.RunID, agentrun.Cancelled, 0)); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit Worker release: %w", err)
	}
	return true, nil
}

func (s *Store) RunRelease(ctx context.Context, id string) (string, bool, error) {
	var uid string
	err := s.db.QueryRowContext(ctx, `SELECT pod_uid FROM agent_run_releases WHERE worker_id=?`, id).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read Worker drain intent: %w", err)
	}
	return uid, true, nil
}

func (s *Store) DrainingRuns(ctx context.Context, id string) ([]agentrun.Job, error) {
	rows, err := s.db.QueryContext(ctx, agentRunSelect+`,r.owner_user_id,r.pod_uid,r.worker_cursor,r.volume_uid,r.dispatch_at,COALESCE(d.runtime_version,''),r.observed_runtime_version`+agentRunFrom+`
		WHERE r.worker_id=? AND r.status IN ('dispatching','running') ORDER BY r.id`, id)
	if err != nil {
		return nil, fmt.Errorf("read draining Runs: %w", err)
	}
	defer rows.Close()
	var jobs []agentrun.Job
	for rows.Next() {
		j := agentrun.Job{Draining: true}
		var dispatch int64
		if err := rows.Scan(&j.RunID, &j.ConversationID, &j.DefinitionID, &j.WorkerID, &j.Status, &j.Revision, &j.ContentID,
			&j.Owner, &j.PodUID, &j.WorkerCursor, &j.VolumeUID, &dispatch, &j.RequiredRuntimeVersion, &j.ObservedRuntimeVersion); err != nil {
			return nil, fmt.Errorf("scan draining Run: %w", err)
		}
		j.DispatchAt = time.Unix(dispatch, 0)
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

func (s *Store) FinishRunRelease(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM agent_run_releases WHERE worker_id=?`, id)
	if err != nil {
		return fmt.Errorf("settle Worker drain intent: %w", err)
	}
	return nil
}
