package sqlite

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
)

// GrantCustomOMP accepts the immutable bundle and its environment grant atomically.
func (s *Store) GrantCustomOMP(ctx context.Context, id string, bundle agentconfig.CustomOMPBundle) error {
	summary, err := bundle.Summary()
	if err != nil {
		return err
	}
	// Normalize definition object ordering before comparing an idempotent publication.
	var definition map[string]json.RawMessage
	if err := json.Unmarshal(bundle.Definition, &definition); err != nil {
		return err
	}
	bundle.Definition, err = json.Marshal(definition)
	if err != nil {
		return err
	}
	data, err := json.Marshal(bundle)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin custom OMP acceptance: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO custom_omp_versions VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, summary.ConfigID, summary.Revision, string(data)); err != nil {
		return fmt.Errorf("publish custom OMP revision: %w", err)
	}
	var existing string
	if err := tx.QueryRowContext(ctx, `SELECT bundle FROM custom_omp_versions WHERE config_id=? AND revision=?`, summary.ConfigID, summary.Revision).Scan(&existing); err != nil {
		return fmt.Errorf("read published custom OMP revision: %w", err)
	}
	if existing != string(data) {
		return fmt.Errorf("custom OMP revision already has different content: %w", apperr.ErrConflict)
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO custom_omp_grants SELECT id, ?, ? FROM containers WHERE id=? ON CONFLICT DO NOTHING`, summary.ConfigID, summary.Revision, id)
	if err != nil {
		return fmt.Errorf("grant custom OMP revision: %w", err)
	}
	var count, size int
	if err := tx.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(length(CAST(bundle AS BLOB))),0) FROM custom_omp_grants JOIN custom_omp_versions USING(config_id,revision) WHERE container_id=?`, id).Scan(&count, &size); err != nil {
		return fmt.Errorf("read custom OMP projection size: %w", err)
	}
	if count == 0 {
		return fmt.Errorf("custom OMP environment: %w", apperr.ErrNotFound)
	}
	if count > 16 || size+count+2 > agentconfig.CustomOMPMaxProjection {
		return fmt.Errorf("custom OMP environment projection exceeds its limit: %w", apperr.ErrInvalid)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE containers SET desired_revision=desired_revision+1 WHERE id=?`, id); err != nil {
			return fmt.Errorf("advance custom OMP environment revision: %w", err)
		}
	}
	return tx.Commit()
}

func (s *Store) CustomOMPBundles(ctx context.Context, id string) ([]agentconfig.CustomOMPBundle, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT bundle FROM custom_omp_grants JOIN custom_omp_versions USING(config_id,revision) WHERE container_id=? ORDER BY config_id,revision`, id)
	if err != nil {
		return nil, fmt.Errorf("read authorized custom OMP versions: %w", err)
	}
	defer rows.Close()
	var bundles []agentconfig.CustomOMPBundle
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		bundle, err := agentconfig.ParseCustomOMPBundle(raw)
		if err != nil {
			return nil, err
		}
		bundles = append(bundles, bundle)
	}
	return bundles, rows.Err()
}
