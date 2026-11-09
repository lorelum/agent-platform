package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"github.com/lorelum/agent-platform/internal/environment"
)

func (s *Store) SaveLarkConfig(ctx context.Context, c connections.LarkConfig) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO lark_configs(id,name,app_id,brand) VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET name=excluded.name,app_id=excluded.app_id,brand=excluded.brand`, c.ID, c.Name, c.AppID, c.Brand)
	if err != nil {
		return mapStorageError("save stable Lark application", err)
	}
	return nil
}
func (s *Store) GetLarkConfig(ctx context.Context, id string) (connections.LarkConfig, error) {
	var c connections.LarkConfig
	err := s.db.QueryRowContext(ctx, `SELECT id,name,app_id,brand FROM lark_configs WHERE id=?`, id).Scan(&c.ID, &c.Name, &c.AppID, &c.Brand)
	if errors.Is(err, sql.ErrNoRows) {
		return c, apperr.ErrNotFound
	}
	if err != nil {
		return c, fmt.Errorf("read Lark application: %w", err)
	}
	return c, nil
}
func (s *Store) ListLarkConfigs(ctx context.Context) ([]connections.LarkConfig, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,app_id,brand FROM lark_configs ORDER BY name,id`)
	if err != nil {
		return nil, fmt.Errorf("list Lark applications: %w", err)
	}
	defer rows.Close()
	out := make([]connections.LarkConfig, 0)
	for rows.Next() {
		var c connections.LarkConfig
		if err := rows.Scan(&c.ID, &c.Name, &c.AppID, &c.Brand); err != nil {
			return nil, fmt.Errorf("scan Lark application: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
func (s *Store) DeleteLarkConfig(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM lark_configs WHERE id=?`, id)
	if err != nil {
		return mapStorageError("delete Lark application (workers still reference it)", err)
	}
	return nil
}
func (s *Store) LarkConfigWorkers(ctx context.Context, id string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT container_id FROM container_lark_configs WHERE config_id=? ORDER BY container_id`, id)
	if err != nil {
		return nil, fmt.Errorf("list Lark references: %w", err)
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
func (s *Store) ContainerLarkConfig(ctx context.Context, id string) (string, error) {
	var selected string
	err := s.db.QueryRowContext(ctx, `SELECT config_id FROM container_lark_configs WHERE container_id=?`, id).Scan(&selected)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read Lark selection: %w", err)
	}
	return selected, nil
}

// AcceptLarkSelection changes only this worker, under the existing lifecycle lock.
// A revision conflict is never replayed; the caller reads the resulting selection.
func (s *Store) AcceptLarkSelection(ctx context.Context, id, configID string, revision int64, maintenance bool) (environment.Container, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return environment.Container{}, fmt.Errorf("begin Lark selection: %w", err)
	}
	defer tx.Rollback()
	c, err := scanContainer(tx.QueryRowContext(ctx, containerSelect+` WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, apperr.ErrNotFound
	}
	if err != nil {
		return c, err
	}
	refs, _, err := environment.PrepareResidentUpdate(c, revision, maintenance, false)
	if err != nil {
		return c, err
	}
	if c.Status == "running" && !maintenance {
		return c, fmt.Errorf("Lark selection requires explicit maintenance: %w", apperr.ErrConflict)
	}
	if refs.Combination == nil || refs.Combination.LarkVersion != connections.LarkVersion || refs.VolumeClaims["worker-content"] == "" {
		return c, fmt.Errorf("update the complete combination for Lark support first: %w", apperr.ErrConflict)
	}
	if configID == "" {
		_, err = tx.ExecContext(ctx, `DELETE FROM container_lark_configs WHERE container_id=?`, id)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO container_lark_configs(container_id,config_id) VALUES(?,?) ON CONFLICT(container_id) DO UPDATE SET config_id=excluded.config_id`, id, configID)
	}
	if err != nil {
		return c, mapStorageError("accept Lark selection", err)
	}
	// Selection itself is in the Pod template, not a mutable ConfigMap switch.
	if _, err = tx.ExecContext(ctx, `UPDATE containers SET desired_revision=desired_revision+1,updated_at=datetime('now') WHERE id=? AND desired_revision=?`, id, revision); err != nil {
		return c, fmt.Errorf("save Lark revision: %w", err)
	}
	c.DesiredRevision++
	if err = tx.Commit(); err != nil {
		return c, fmt.Errorf("commit Lark selection: %w", err)
	}
	return c, nil
}
