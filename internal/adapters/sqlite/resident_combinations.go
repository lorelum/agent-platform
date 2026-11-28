package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	apperr "github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	controlplane "github.com/lorelum/agent-platform/internal/controlplane"
	environment "github.com/lorelum/agent-platform/internal/environment"
	workerimage "github.com/lorelum/agent-platform/internal/image"
	"github.com/lorelum/agent-platform/internal/native/paseo"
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

func pinResidentCandidate(ctx context.Context, tx *sql.Tx, input *controlplane.CreateEnvironmentInput) error {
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
	if target.PaseoLinkVersion != "" && !input.PaseoLinkEnabled {
		return fmt.Errorf("central Paseo is not configured: %w", apperr.ErrConflict)
	}
	if input.LarkConfigID != "" && target.LarkVersion != connections.LarkVersion {
		return fmt.Errorf("initial Lark binding requires a verified compatible complete combination: %w", apperr.ErrConflict)
	}
	refs, err := environment.CreationRefs(c.ID, target, input.GitHubConfigID)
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
func (s *Store) ReplayResidentUpdate(ctx context.Context, id, key string, revision int64, target environment.ResidentCombination) (environment.Container, bool, error) {
	return replayResidentUpdate(ctx, s.db, id, key, revision, target)
}

func replayResidentUpdate(ctx context.Context, q queryer, id, key string, revision int64, target environment.ResidentCombination) (environment.Container, bool, error) {
	if key == "" {
		return environment.Container{}, false, fmt.Errorf("Idempotency-Key required: %w", apperr.ErrInvalid)
	}
	var savedTarget string
	var savedRevision int64
	err := q.QueryRowContext(ctx, `SELECT target_json,revision FROM resident_updates WHERE container_id=? AND idempotency_key=?`, id, key).Scan(&savedTarget, &savedRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return environment.Container{}, false, nil
	}
	if err != nil {
		return environment.Container{}, false, fmt.Errorf("read resident update key: %w", err)
	}
	if revision+1 != savedRevision {
		return environment.Container{}, false, fmt.Errorf("update key reused: %w", apperr.ErrConflict)
	}
	var refs environment.K8sRefs
	if json.Unmarshal([]byte(savedTarget), &refs) != nil || refs.Combination == nil || !environment.SameResidentCombination(*refs.Combination, target) {
		return environment.Container{}, false, fmt.Errorf("update key target differs: %w", apperr.ErrConflict)
	}
	c, err := scanContainer(q.QueryRowContext(ctx, containerSelect+` WHERE id=?`, id))
	c.K8sRefsJSON, c.DesiredRevision = savedTarget, savedRevision
	return c, true, err
}

// AcceptResidentUpdate checks and fixes the current registered target in one transaction.
func (s *Store) AcceptResidentUpdate(ctx context.Context, id, key string, revision int64, target environment.ResidentCombination, observedServerID string) (environment.Container, bool, error) {
	if key == "" {
		return environment.Container{}, false, fmt.Errorf("Idempotency-Key required: %w", apperr.ErrInvalid)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return environment.Container{}, false, fmt.Errorf("begin resident update: %w", err)
	}
	defer tx.Rollback()
	if accepted, replay, err := replayResidentUpdate(ctx, tx, id, key, revision, target); err != nil || replay {
		return accepted, replay, err
	}
	c, err := scanContainer(tx.QueryRowContext(ctx, containerSelect+` WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return environment.Container{}, false, apperr.ErrNotFound
	}
	if err != nil {
		return environment.Container{}, false, fmt.Errorf("read resident for update: %w", err)
	}
	refs, selected, err := environment.PrepareResidentUpdate(c, revision)
	if err != nil {
		return environment.Container{}, false, err
	}
	previous := refs.StandaloneRollbackTarget()
	rollback := previous != nil && environment.SameResidentCombination(*previous, target)
	currentMode := refs.Combination.PaseoLinkVersion
	if !rollback && currentMode == paseo.RemoteLinkVersion && target.PaseoLinkVersion != paseo.RemoteLinkVersion {
		return environment.Container{}, false, fmt.Errorf("remote Paseo requires the saved standalone rollback target: %w", apperr.ErrConflict)
	}
	if !rollback {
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
	if target.PaseoLinkVersion != "" {
		if refs.PaseoServerID == "" {
			refs.PaseoServerID = observedServerID
		}
		if !paseo.ValidServerID(refs.PaseoServerID) || refs.Service != id ||
			(observedServerID != "" && refs.PaseoServerID != observedServerID) {
			return environment.Container{}, false, fmt.Errorf("verified Paseo identity and Service required: %w", apperr.ErrConflict)
		}
		if currentMode == "" {
			refs.PaseoLegacyTarget = refs.Combination
		}
	}
	refs = environment.ApplyResidentTarget(id, refs, target)
	raw, err := json.Marshal(refs)
	if err != nil {
		return environment.Container{}, false, fmt.Errorf("encode resident target: %w", err)
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO resident_updates(container_id,idempotency_key,maintenance,target_json,revision,request_omp_config_id) VALUES(?,?,0,?,?,'')`, id, key, string(raw), revision+1); err != nil {
		return environment.Container{}, false, mapStorageError("accept resident update", err)
	}
	result, err := tx.ExecContext(ctx, `UPDATE containers SET k8s_refs_json=?,desired_revision=desired_revision+1,status=CASE WHEN status='failed' THEN 'creating' ELSE status END,failure_reason=NULL,updated_at=datetime('now') WHERE id=? AND desired_revision=?`, string(raw), id, revision)
	if err != nil {
		return environment.Container{}, false, fmt.Errorf("save resident target: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return environment.Container{}, false, fmt.Errorf("confirm resident revision: %w", err)
		}
		return environment.Container{}, false, fmt.Errorf("resident revision changed: %w", apperr.ErrConflict)
	}
	c.K8sRefsJSON = string(raw)
	c.DesiredRevision++
	if c.Status == "failed" {
		c.Status = "creating"
		c.FailureReason = ""
	}
	if err := tx.Commit(); err != nil {
		return environment.Container{}, false, fmt.Errorf("commit resident target: %w", err)
	}
	return c, false, nil
}
