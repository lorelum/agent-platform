package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	apperr "github.com/lorelum/agent-platform/internal/apperr"
	connections "github.com/lorelum/agent-platform/internal/assembly/connections"
	environment "github.com/lorelum/agent-platform/internal/environment"
)

// GitHubConfig contains metadata only; credentials never enter ordinary storage.

func (s *Store) CreateGitHubConfig(ctx context.Context, c connections.GitHubConfig) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO github_configs(id,name,account_id,login,secret_name) VALUES(?,?,?,?,?)`, c.ID, c.Name, c.AccountID, c.Login, c.SecretName)
	if err != nil {
		return mapStorageError("create GitHub configuration", err)
	}
	return nil
}
func (s *Store) GetGitHubConfig(ctx context.Context, id string) (connections.GitHubConfig, error) {
	var c connections.GitHubConfig
	err := s.db.QueryRowContext(ctx, `SELECT id,name,account_id,login,secret_name FROM github_configs WHERE id=?`, id).Scan(&c.ID, &c.Name, &c.AccountID, &c.Login, &c.SecretName)
	if errors.Is(err, sql.ErrNoRows) {
		return c, apperr.ErrNotFound
	}
	if err != nil {
		return c, fmt.Errorf("read GitHub configuration: %w", err)
	}
	return c, nil
}

func (s *Store) UpdateGitHubAccount(ctx context.Context, id string, account connections.Account) error {
	result, err := s.db.ExecContext(ctx, `UPDATE github_configs SET login=?,account_id=? WHERE id=? AND (account_id=0 OR account_id=?)`, account.Login, account.ID, id, account.ID)
	if err != nil {
		return fmt.Errorf("refresh GitHub login: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read GitHub login update result: %w", err)
	}
	if rows == 0 {
		return apperr.ErrConflict
	}
	return nil
}
func (s *Store) ListGitHubConfigs(ctx context.Context) ([]connections.GitHubConfig, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,account_id,login,secret_name FROM github_configs ORDER BY name,id`)
	if err != nil {
		return nil, fmt.Errorf("list GitHub configurations: %w", err)
	}
	defer rows.Close()
	items := make([]connections.GitHubConfig, 0)
	for rows.Next() {
		var c connections.GitHubConfig
		if err := rows.Scan(&c.ID, &c.Name, &c.AccountID, &c.Login, &c.SecretName); err != nil {
			return nil, fmt.Errorf("scan GitHub configuration: %w", err)
		}
		items = append(items, c)
	}
	return items, rows.Err()
}
func (s *Store) DeleteGitHubConfig(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM github_configs WHERE id=?`, id)
	if err != nil {
		return mapStorageError("delete GitHub configuration (referenced workers must disconnect first)", err)
	}
	return nil
}
func (s *Store) GitHubConfigWorkers(ctx context.Context, id string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT container_id FROM container_github_configs WHERE config_id=? ORDER BY container_id`, id)
	if err != nil {
		return nil, fmt.Errorf("list GitHub configuration references: %w", err)
	}
	defer rows.Close()
	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan GitHub reference: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
func (s *Store) ContainerGitHubConfig(ctx context.Context, id string) (string, error) {
	var selected string
	err := s.db.QueryRowContext(ctx, `SELECT config_id FROM container_github_configs WHERE container_id=?`, id).Scan(&selected)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read worker GitHub selection: %w", err)
	}
	return selected, nil
}
func pinGitHubConfig(ctx context.Context, tx *sql.Tx, id, configID string) error {
	if configID == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO container_github_configs(container_id,config_id) VALUES(?,?)`, id, configID)
	if err != nil {
		return mapStorageError("save worker GitHub selection", err)
	}
	return nil
}

// SelectGitHubConfig changes only authorization supply, never the saved programs.
// Revision CAS and the FK keep deletion and concurrent maintenance fail-closed.
func (s *Store) SelectGitHubConfig(ctx context.Context, id, configID string, revision int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin GitHub selection: %w", err)
	}
	defer tx.Rollback()
	c, err := scanContainer(tx.QueryRowContext(ctx, containerSelect+` WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return apperr.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("read worker: %w", err)
	}
	if err := environment.ValidateConnectionSelection(c, revision); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM container_github_configs WHERE container_id=?`, id); err != nil {
		return fmt.Errorf("clear GitHub selection: %w", err)
	}
	if err = pinGitHubConfig(ctx, tx, id, configID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE containers SET desired_revision=desired_revision+1,updated_at=datetime('now') WHERE id=?`, id); err != nil {
		return fmt.Errorf("save GitHub selection revision: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit GitHub selection: %w", err)
	}
	return nil
}
