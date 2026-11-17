package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	apperr "github.com/lorelum/agent-platform/internal/apperr"
	agentconfig "github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	controlplane "github.com/lorelum/agent-platform/internal/controlplane"
	environment "github.com/lorelum/agent-platform/internal/environment"
	workerimage "github.com/lorelum/agent-platform/internal/image"
	"strings"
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
		// Legacy storage callers only ever created the Codex resident.
		if c.Framework != "codex" {
			return requireFrameworkImage(ctx, tx, c.Framework)
		}
		agents = []string{"codex"}
	}
	combination, err := readResidentCandidate(ctx, tx)
	if err != nil {
		return err
	}
	target, err := combination.ForAgents(agents)
	if err != nil {
		return err
	}
	if input.InitialMCP != nil && target.MCPVersion != "1" {
		return fmt.Errorf("initial MCP requires a verified compatible complete combination: %w", apperr.ErrConflict)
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

// ReplayResidentUpdate checks an accepted operation before callers perform
// external Secret writes. The lifecycle lock serializes this check with acceptance.
func (s *Store) ReplayResidentUpdate(ctx context.Context, id, key string, revision int64, maintenance bool, ompConfigID string, target environment.ResidentCombination) (environment.Container, bool, error) {
	return replayResidentUpdate(ctx, s.db, id, key, revision, maintenance, strings.TrimSpace(ompConfigID), target)
}

func replayResidentUpdate(ctx context.Context, q queryer, id, key string, revision int64, maintenance bool, ompConfigID string, target environment.ResidentCombination) (environment.Container, bool, error) {
	if key == "" {
		return environment.Container{}, false, fmt.Errorf("Idempotency-Key required: %w", apperr.ErrInvalid)
	}
	var savedMaintenance bool
	var savedTarget string
	var savedRevision int64
	var savedOMPConfigID sql.NullString
	err := q.QueryRowContext(ctx, `SELECT maintenance,target_json,revision,request_omp_config_id FROM resident_updates WHERE container_id=? AND idempotency_key=?`, id, key).Scan(&savedMaintenance, &savedTarget, &savedRevision, &savedOMPConfigID)
	if errors.Is(err, sql.ErrNoRows) {
		return environment.Container{}, false, nil
	}
	if err != nil {
		return environment.Container{}, false, fmt.Errorf("read resident update key: %w", err)
	}
	if !savedOMPConfigID.Valid || ompConfigID != savedOMPConfigID.String || maintenance != savedMaintenance || revision+1 != savedRevision {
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

// AcceptResidentUpdate atomically fixes the verified, confirmed target and retry
// identity. It never resolves a mutable global candidate.
func (s *Store) AcceptResidentUpdate(ctx context.Context, id, key string, revision int64, maintenance bool, omp *agentconfig.AppliedOMPInput, target environment.ResidentCombination) (environment.Container, bool, error) {
	if key == "" {
		return environment.Container{}, false, fmt.Errorf("Idempotency-Key required: %w", apperr.ErrInvalid)
	}
	if err := agentconfig.ValidateAppliedOMP(omp); err != nil {
		return environment.Container{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return environment.Container{}, false, fmt.Errorf("begin resident update: %w", err)
	}
	defer tx.Rollback()
	ompConfigID := ""
	if omp != nil {
		ompConfigID = strings.TrimSpace(omp.ConfigID)
	}
	if accepted, replay, err := replayResidentUpdate(ctx, tx, id, key, revision, maintenance, ompConfigID, target); err != nil || replay {
		return accepted, replay, err
	}
	c, err := scanContainer(tx.QueryRowContext(ctx, containerSelect+` WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return environment.Container{}, false, apperr.ErrNotFound
	}
	if err != nil {
		return environment.Container{}, false, fmt.Errorf("read resident for update: %w", err)
	}
	refs, selected, err := environment.PrepareResidentUpdate(c, revision, maintenance, omp != nil)
	if err != nil {
		return environment.Container{}, false, err
	}
	projected, err := target.ForAgents(selected)
	if err != nil {
		return environment.Container{}, false, err
	}
	if !environment.SameResidentCombination(projected, target) {
		return environment.Container{}, false, fmt.Errorf("confirmed target changes saved agent selection: %w", apperr.ErrConflict)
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
	if hasOMP && omp == nil {
		var exists int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM container_omp_configs WHERE container_id=?`, id).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return environment.Container{}, false, fmt.Errorf("target includes OMP but no applied configuration; select ompConfigId: %w", apperr.ErrInvalid)
		}
		if err != nil {
			return environment.Container{}, false, fmt.Errorf("read applied OMP config: %w", err)
		}
	}
	refs = environment.ApplyResidentTarget(id, refs, target)
	raw, err := json.Marshal(refs)
	if err != nil {
		return environment.Container{}, false, fmt.Errorf("encode resident target: %w", err)
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO resident_updates(container_id,idempotency_key,maintenance,target_json,revision,request_omp_config_id) VALUES(?,?,?,?,?,?)`, id, key, maintenance, string(raw), revision+1, ompConfigID); err != nil {
		return environment.Container{}, false, mapStorageError("accept resident update", err)
	}
	if err := pinAppliedOMP(ctx, tx, id, omp); err != nil {
		return environment.Container{}, false, err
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
	if err := tx.Commit(); err != nil {
		return environment.Container{}, false, fmt.Errorf("commit resident target: %w", err)
	}
	return c, false, nil
}
