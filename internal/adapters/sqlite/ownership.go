package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/apperr"
)

// table is a repository-owned SQL identifier, never request input.
func checkOwner(ctx context.Context, q queryer, table, id string) error {
	a, external := accounts.RequestAccess(ctx)
	if !external {
		return nil
	}
	var owner sql.NullString
	if err := q.QueryRowContext(ctx, "SELECT owner_user_id FROM "+table+" WHERE id=?", id).Scan(&owner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return apperr.ErrNotFound
		}
		return fmt.Errorf("read resource owner: %w", err)
	}
	if !owner.Valid || owner.String != a.OwnerID {
		return accounts.ErrForbidden
	}
	return nil
}

// Deletion retains owner facts without retaining an assemblable source row.
func checkConnectionDeleteOwner(ctx context.Context, q queryer, table, id string) error {
	a, external := accounts.RequestAccess(ctx)
	if !external {
		return nil
	}
	var owner sql.NullString
	err := q.QueryRowContext(ctx, "SELECT owner_user_id FROM "+table+" WHERE id=? UNION ALL SELECT owner_user_id FROM connection_cleanup WHERE source_table=? AND source_id=? LIMIT 1", id, table, id).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return apperr.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("read connection cleanup owner: %w", err)
	}
	if !owner.Valid || owner.String != a.OwnerID {
		return accounts.ErrForbidden
	}
	return nil
}

// requireReference runs inside the existing acceptance transaction. It also
// protects maintenance and internal paths from crossing private owners.
func requireReference(ctx context.Context, q queryer, worker, table, resource string) error {
	if resource == "" {
		return nil
	}
	if isPublic(resource) {
		kind := publicKind(table)
		if table == "skill_templates" {
			kind = "skill"
		}
		if kind == "" {
			return apperr.ErrInvalid
		}
		if err := checkOwner(ctx, q, "containers", worker); err != nil {
			return err
		}
		return requirePublic(ctx, q, resource, kind)
	}
	var matching bool
	err := q.QueryRowContext(ctx, "SELECT COALESCE(c.owner_user_id,'')=COALESCE(r.owner_user_id,'') FROM containers c JOIN "+table+" r ON r.id=? WHERE c.id=?", resource, worker).Scan(&matching)
	if err != nil || !matching {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check private reference: %w", err)
		}
		return fmt.Errorf("private resource does not belong to worker owner: %w", apperr.ErrConflict)
	}
	return nil
}

func (s *Store) ResourceOwner(ctx context.Context, table, id string) (string, error) {
	switch table {
	case "containers", "catalog_profiles", "omp_configs", "github_configs", "lark_configs", "skills", "skill_templates", "instructions", "mcp_sources", "plugin_sources":
	default:
		return "", apperr.ErrInvalid
	}
	var owner sql.NullString
	query := "SELECT owner_user_id FROM " + table + " WHERE id=?"
	args := []any{id}
	switch table {
	case "github_configs", "lark_configs", "mcp_sources":
		query += " UNION ALL SELECT owner_user_id FROM connection_cleanup WHERE source_table=? AND source_id=? LIMIT 1"
		args = append(args, table, id)
	}
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&owner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", apperr.ErrNotFound
		}
		return "", fmt.Errorf("read worker owner: %w", err)
	}
	if !owner.Valid {
		return "", fmt.Errorf("worker ownership migration required: %w", apperr.ErrConflict)
	}
	return owner.String, nil
}
