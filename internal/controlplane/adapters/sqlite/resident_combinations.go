package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/connections"
	environment "github.com/lorelum/agent-platform/internal/controlplane/environment"
	apperr "github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/support/workerimage"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
)

// ResidentCombination is registered only after the complete set has passed its
// release smoke. Registration is a trusted operator assertion, not a tag probe.

func readResidentCandidate(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (environment.ResidentCombination, error) {
	var raw string
	if err := q.QueryRowContext(ctx, `SELECT combination_json FROM resident_candidate WHERE singleton=1`).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return environment.ResidentCombination{}, fmt.Errorf("complete resident candidate unavailable: %w", workerimage.ErrFrameworkImageUnavailable)
		}
		return environment.ResidentCombination{}, fmt.Errorf("read resident candidate: %w", err)
	}
	var combination environment.ResidentCombination
	if err := json.Unmarshal([]byte(raw), &combination); err != nil {
		return combination, fmt.Errorf("decode resident candidate: %w", err)
	}
	if err := combination.Validate(); err != nil {
		return combination, fmt.Errorf("stored resident candidate: %w", err)
	}
	return combination, nil
}

func (s *Store) GetResidentCandidate(ctx context.Context) (environment.ResidentCombination, error) {
	return readResidentCandidate(ctx, s.db)
}

func (s *Store) SetResidentCandidate(ctx context.Context, combination environment.ResidentCombination) error {
	if err := combination.Validate(); err != nil {
		return fmt.Errorf("%w: %w", apperr.ErrInvalid, err)
	}
	raw, err := json.Marshal(combination)
	if err != nil {
		return fmt.Errorf("encode candidate: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO resident_candidate(singleton,combination_json) VALUES(1,?) ON CONFLICT(singleton) DO UPDATE SET combination_json=excluded.combination_json`, string(raw))
	if err != nil {
		return fmt.Errorf("register complete candidate: %w", err)
	}
	return nil
}

func pinResidentCandidate(ctx context.Context, tx *sql.Tx, input *usecase.CreateEnvironmentInput) error {
	c := &input.Container
	agents := input.ResidentAgents
	if len(agents) == 0 {
		return fmt.Errorf("explicit resident agents are required: %w", apperr.ErrInvalid)
	}
	combination, err := readResidentCandidate(ctx, tx)
	if err != nil {
		return err
	}
	target, err := combination.ForAgents(agents)
	if err != nil {
		return err
	}
	if err := target.ValidateBridgeMode(input.CentralEnabled); err != nil {
		return err
	}
	if input.LarkConfigID != "" && target.LarkVersion != connections.LarkVersion {
		return fmt.Errorf("initial Lark binding requires a verified compatible complete combination: %w", apperr.ErrConflict)
	}
	refs, err := environment.CreationRefs(c.ID, target, input.GitHubConfigID, input.CentralEnabled)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(refs)
	if err != nil {
		return fmt.Errorf("encode accepted resident target: %w", err)
	}
	c.K8sRefsJSON = string(raw)
	return nil
}

// ReplayResidentUpdate returns an immutable accepted target.
func (s *Store) ReplayResidentUpdate(ctx context.Context, id string, req usecase.ResidentUpdate) (environment.Container, bool, error) {
	return replayResidentUpdate(ctx, s.db, id, req)
}

func replayResidentUpdate(ctx context.Context, q queryer, id string, req usecase.ResidentUpdate) (environment.Container, bool, error) {
	if req.Key == "" {
		return environment.Container{}, false, fmt.Errorf("Idempotency-Key required: %w", apperr.ErrInvalid)
	}
	var savedTarget string
	var savedRevision int64
	var mode string
	err := q.QueryRowContext(ctx, `SELECT target_json,revision,COALESCE(mode,'reject_if_busy') FROM resident_updates WHERE container_id=? AND idempotency_key=?`, id, req.Key).Scan(&savedTarget, &savedRevision, &mode)
	if errors.Is(err, sql.ErrNoRows) {
		return environment.Container{}, false, nil
	}
	if err != nil {
		return environment.Container{}, false, fmt.Errorf("read resident update key: %w", err)
	}
	if req.Revision+1 != savedRevision || mode != req.Mode {
		return environment.Container{}, false, fmt.Errorf("update key reused: %w", apperr.ErrConflict)
	}
	refs, err := environment.ParseK8sRefs(savedTarget)
	if err != nil || refs.Combination == nil || !environment.SameResidentCombination(*refs.Combination, req.Target) {
		return environment.Container{}, false, fmt.Errorf("update key target differs: %w", apperr.ErrConflict)
	}
	c, err := scanContainer(q.QueryRowContext(ctx, containerSelect+` WHERE id=?`, id))
	c.K8sRefsJSON, c.DesiredRevision = savedTarget, savedRevision
	return c, true, err
}

func (s *Store) ActiveResidentRuns(ctx context.Context, id string) (int, error) {
	return activeResidentRuns(ctx, s.db, id)
}

func activeResidentRuns(ctx context.Context, q queryer, id string) (int, error) {
	var count int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_runs WHERE worker_id=? AND status IN ('accepted','dispatching','running')`, id).Scan(&count); err != nil {
		return 0, fmt.Errorf("count active worker runs: %w", err)
	}
	return count, nil
}

// Reserve the writer before reading Run state. A later Run is not fenced.
func (s *Store) AcceptResidentUpdate(ctx context.Context, id string, req usecase.ResidentUpdate, observedStatus string) (environment.Container, bool, error) {
	var accepted environment.Container
	var replay bool
	err := s.withImmediateTx(ctx, func(tx queryer) error {
		var err error
		accepted, replay, err = acceptResidentUpdate(ctx, tx, id, req, observedStatus)
		return err
	})
	if errors.Is(err, errImmediateBusy) {
		return environment.Container{}, false, fmt.Errorf("%w: %w", apperr.ErrOperationBusy, err)
	}
	if err != nil {
		return environment.Container{}, false, err
	}
	return accepted, replay, nil
}

func acceptResidentUpdate(ctx context.Context, tx queryer, id string, req usecase.ResidentUpdate, observedStatus string) (environment.Container, bool, error) {
	target, revision := req.Target, req.Revision
	if accepted, replay, err := replayResidentUpdate(ctx, tx, id, req); err != nil || replay {
		return accepted, replay, err
	}
	c, err := scanContainer(tx.QueryRowContext(ctx, containerSelect+` WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return environment.Container{}, false, apperr.ErrNotFound
	}
	if err != nil {
		return environment.Container{}, false, fmt.Errorf("read resident for update: %w", err)
	}
	if c.Status != observedStatus {
		return environment.Container{}, false, fmt.Errorf("resident status changed: %w", apperr.ErrConflict)
	}
	refs, selected, err := environment.PrepareResidentUpdate(c, revision)
	if err != nil {
		return environment.Container{}, false, err
	}
	candidate, err := readResidentCandidate(ctx, tx)
	if err != nil {
		return environment.Container{}, false, err
	}
	projected, err := candidate.ForAgents(selected)
	if err != nil {
		return environment.Container{}, false, err
	}
	if !environment.SameResidentCombination(projected, target) {
		return environment.Container{}, false, fmt.Errorf("registered candidate changed; check and confirm again: %w", apperr.ErrConflict)
	}
	if c.Status != environment.StatusFailed && environment.SameResidentImages(*refs.Combination, target) {
		return environment.Container{}, false, fmt.Errorf("运行镜像没有变化: %w", apperr.ErrConflict)
	}
	if target.LarkVersion == "" {
		var references int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM container_lark_configs WHERE container_id=?`, id).Scan(&references); err != nil {
			return environment.Container{}, false, fmt.Errorf("read Lark selection for target: %w", err)
		}
		if references != 0 {
			return environment.Container{}, false, fmt.Errorf("selected Lark application requires a compatible target: %w", apperr.ErrConflict)
		}
	}
	if target.MCPVersion != "1" {
		var accepted int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM container_mcp WHERE container_id=?`, id).Scan(&accepted); err != nil {
			return environment.Container{}, false, fmt.Errorf("read accepted MCP for target: %w", err)
		}
		if accepted != 0 {
			return environment.Container{}, false, fmt.Errorf("accepted MCP requires a compatible target: %w", apperr.ErrConflict)
		}
	}
	if target.GHVersion == "" {
		var references int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM container_github_configs WHERE container_id=?`, id).Scan(&references); err != nil {
			return environment.Container{}, false, fmt.Errorf("read GitHub selection for target: %w", err)
		}
		if references != 0 {
			return environment.Container{}, false, fmt.Errorf("selected GitHub configuration requires a managed gh target: %w", apperr.ErrConflict)
		}
	}
	hasOMP := false
	if _, ok := target.Agents["omp"]; ok {
		hasOMP = true
	}
	if hasOMP {
		var exists int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM container_omp_configs WHERE container_id=?`, id).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return environment.Container{}, false, fmt.Errorf("accepted OMP configuration missing: %w", apperr.ErrConflict)
		}
		if err != nil {
			return environment.Container{}, false, fmt.Errorf("read applied OMP config: %w", err)
		}
	}
	active, err := activeResidentRuns(ctx, tx, id)
	if err != nil {
		return environment.Container{}, false, err
	}
	if active > 0 && req.Mode != usecase.ForceUpdate {
		return environment.Container{}, false, fmt.Errorf("有 %d 个未完成的 Custom Run，请等待完成或确认强制更新: %w", active, apperr.ErrConflict)
	}
	actor := accounts.ActorID(ctx)
	if req.Mode == usecase.ForceUpdate {
		access, ok := accounts.RequestAccess(ctx)
		if !ok || actor == "" || access.OwnerID != c.OwnerUserID {
			return environment.Container{}, false, fmt.Errorf("force requires an authorized actor: %w", apperr.ErrConflict)
		}
	}
	refs = environment.ApplyResidentTarget(id, refs, target)
	raw, err := json.Marshal(refs)
	if err != nil {
		return environment.Container{}, false, fmt.Errorf("encode resident target: %w", err)
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO resident_updates
		(container_id,idempotency_key,maintenance,target_json,revision,request_omp_config_id,mode,actor_user_id,active_run_count)
		VALUES(?,?,0,?,?,'',?,?,?)`, id, req.Key, string(raw), revision+1, req.Mode, actor, active); err != nil {
		return environment.Container{}, false, mapStorageError("accept resident update", err)
	}
	_, err = tx.ExecContext(ctx, `UPDATE containers SET k8s_refs_json=?,desired_revision=desired_revision+1,status=CASE WHEN status='failed' THEN 'creating' ELSE status END,failure_reason=NULL,updated_at=datetime('now') WHERE id=? AND desired_revision=?`, string(raw), id, revision)
	if err != nil {
		return environment.Container{}, false, fmt.Errorf("save resident target: %w", err)
	}
	c.K8sRefsJSON = string(raw)
	c.DesiredRevision++
	if c.Status == "failed" {
		c.Status = "creating"
		c.FailureReason = ""
	}
	return c, false, nil
}
