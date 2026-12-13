package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"

	"github.com/lorelum/agent-platform/internal/controlplane/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

func (s *Store) SaveLarkConfig(ctx context.Context, c connections.LarkConfig) error {
	if _, err := s.GetLarkConfig(ctx, c.ID); err != nil && !errors.Is(err, apperr.ErrNotFound) {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO lark_configs(id,name,app_id,brand,owner_user_id) VALUES(?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET name=excluded.name,app_id=excluded.app_id,brand=excluded.brand`, c.ID, c.Name, c.AppID, c.Brand, nullableString(accounts.OwnerID(ctx)))
	if err != nil {
		return mapStorageError("save stable Lark application", err)
	}
	return nil
}
func (s *Store) GetLarkConfig(ctx context.Context, id string) (connections.LarkConfig, error) {
	if err := checkOwner(ctx, s.db, "lark_configs", id); err != nil {
		return connections.LarkConfig{}, err
	}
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
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,app_id,brand FROM lark_configs WHERE (?='' OR owner_user_id=?) ORDER BY name,id`, accounts.OwnerID(ctx), accounts.OwnerID(ctx))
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
	if err := checkConnectionDeleteOwner(ctx, s.db, "lark_configs", id); err != nil {
		return err
	}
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

func pinLarkConfig(ctx context.Context, tx *sql.Tx, id, configID string) error {
	if err := requireReference(ctx, tx, id, "lark_configs", configID); err != nil {
		return err
	}
	if configID == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO container_lark_configs(container_id,config_id) VALUES(?,?)`, id, configID)
	if err != nil {
		return mapStorageError("save worker Lark binding", err)
	}
	return nil
}

func (s *Store) SetContainerLarkConfig(ctx context.Context, id, configID string) error {
	if err := requireReference(ctx, s.db, id, "lark_configs", configID); err != nil {
		return err
	}
	var err error
	if configID == "" {
		_, err = s.db.ExecContext(ctx, `DELETE FROM container_lark_configs WHERE container_id=?`, id)
	} else {
		_, err = s.db.ExecContext(ctx, `INSERT INTO container_lark_configs(container_id,config_id) VALUES(?,?) ON CONFLICT(container_id) DO UPDATE SET config_id=excluded.config_id`, id, configID)
	}
	if err != nil {
		return mapStorageError("accept Lark selection", err)
	}
	return nil
}
