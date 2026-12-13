package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

const accountSelect = `SELECT id,username,password_hash,admin,enabled,credential_revision,must_change_password FROM accounts`

func scanAccount(row rowScanner) (accounts.User, error) {
	var u accounts.User
	err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Admin, &u.Enabled, &u.Revision, &u.MustChangePassword)
	if errors.Is(err, sql.ErrNoRows) {
		return u, fmt.Errorf("account: %w", apperr.ErrNotFound)
	}
	if err != nil {
		return u, fmt.Errorf("read account: %w", err)
	}
	return u, nil
}
func (s *Store) GetAccount(ctx context.Context, id string) (accounts.User, error) {
	return scanAccount(s.db.QueryRowContext(ctx, accountSelect+` WHERE id=?`, id))
}
func (s *Store) FindAccount(ctx context.Context, name string) (accounts.User, error) {
	return scanAccount(s.db.QueryRowContext(ctx, accountSelect+` WHERE username=?`, name))
}
func (s *Store) Administrator(ctx context.Context) (accounts.User, error) {
	return scanAccount(s.db.QueryRowContext(ctx, accountSelect+` WHERE id=(SELECT account_id FROM account_administrator WHERE singleton=1)`))
}
func (s *Store) ListAccounts(ctx context.Context) ([]accounts.User, error) {
	rows, err := s.db.QueryContext(ctx, accountSelect+` WHERE admin=0 ORDER BY username`)
	if err != nil {
		return nil, fmt.Errorf("list accounts: %w", err)
	}
	defer rows.Close()
	users := []accounts.User{}
	for rows.Next() {
		u, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate accounts: %w", err)
	}
	return users, nil
}
func (s *Store) CreateAccount(ctx context.Context, u accounts.User) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin account creation: %w", err)
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO accounts (id,username,password_hash,admin,enabled,credential_revision,must_change_password) VALUES (?,?,?,?,?,?,?)`, u.ID, u.Username, u.PasswordHash, u.Admin, u.Enabled, u.Revision, u.MustChangePassword)
	if err != nil {
		return mapStorageError("create account", err)
	}
	if u.Admin {
		if _, err = tx.ExecContext(ctx, `INSERT INTO account_administrator (singleton,account_id) VALUES (1,?)`, u.ID); err != nil {
			return mapStorageError("bind administrator", err)
		}
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit account creation: %w", err)
	}
	return nil
}
func (s *Store) UpdateAccount(ctx context.Context, u accounts.User, expected int64) error {
	result, err := s.db.ExecContext(ctx, `UPDATE accounts SET password_hash=?,enabled=?,credential_revision=?,must_change_password=? WHERE id=? AND credential_revision=?`, u.PasswordHash, u.Enabled, u.Revision, u.MustChangePassword, u.ID, expected)
	if err != nil {
		return mapStorageError("update account", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("update account result: %w", err)
	}
	if count != 1 {
		return fmt.Errorf("account changed concurrently: %w", apperr.ErrConflict)
	}
	return nil
}
func (s *Store) RenameAccount(ctx context.Context, id, name string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE accounts SET username=? WHERE id=?`, name, id)
	if err != nil {
		return mapStorageError("rename account", err)
	}
	return nil
}
