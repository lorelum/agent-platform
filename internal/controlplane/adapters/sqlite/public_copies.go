package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
)

func copyTable(kind string) string {
	switch kind {
	case "skill":
		return "skills"
	case "instruction":
		return "instructions"
	case "plugin":
		return "plugin_sources"
	case "mcp":
		return "mcp_sources"
	}
	return ""
}

func copyState(ctx context.Context, q queryer, kind, id string) (usecase.PublicCopy, error) {
	var out usecase.PublicCopy
	table := copyTable(kind)
	if table == "" {
		return out, apperr.ErrInvalid
	}
	if err := checkOwner(ctx, q, table, id); err != nil {
		return out, err
	}
	var applied sql.NullString
	if err := q.QueryRowContext(ctx, "SELECT revision,public_copy_version FROM "+table+" WHERE id=?", id).Scan(&out.Revision, &applied); err != nil {
		return out, fmt.Errorf("read private copy: %w", err)
	}
	if !applied.Valid {
		return out, nil
	}
	base, err := publicVersion(ctx, q, applied.String, kind, false)
	if err != nil {
		return out, err
	}
	out.AppliedVersion = base.Version
	next, err := scanPublic(q.QueryRowContext(ctx, publicSelect+` WHERE r.id=? AND NOT v.withdrawn AND `+publicCurrent, base.ResourceID))
	if errors.Is(err, apperr.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if next.Version > base.Version {
		out.Update = &next
	}
	return out, nil
}

func (s *Store) CheckPublicCopy(ctx context.Context, kind, id string) (out usecase.PublicCopy, err error) {
	return copyState(ctx, s.db, kind, id)
}

func (s *Store) ListPublicCopyStatuses(ctx context.Context, kind string) (map[string]usecase.PublicCopyStatus, error) {
	table := copyTable(kind)
	if table == "" {
		return nil, apperr.ErrInvalid
	}
	owner := accounts.OwnerID(ctx)
	query := `SELECT t.id, t.public_copy_version, base.version, COALESCE(cur.id, ''), COALESCE(cur.version, 0)
		FROM ` + table + ` t
		JOIN public_versions base ON base.id = t.public_copy_version
		LEFT JOIN public_versions cur ON cur.resource_id = base.resource_id
			AND cur.version = (SELECT MAX(latest.version) FROM public_versions latest WHERE latest.resource_id = base.resource_id)
			AND NOT cur.withdrawn
			AND cur.version > base.version
		WHERE (? = '' OR t.owner_user_id = ?)
			AND t.public_copy_version IS NOT NULL
			AND t.public_copy_version != ''`
	rows, err := s.db.QueryContext(ctx, query, owner, owner)
	if err != nil {
		return nil, fmt.Errorf("list public copy statuses: %w", err)
	}
	defer rows.Close()
	out := make(map[string]usecase.PublicCopyStatus)
	for rows.Next() {
		var id string
		var st usecase.PublicCopyStatus
		if err := rows.Scan(&id, &st.CopyOf, &st.AppliedVersion, &st.LatestVersionID, &st.LatestVersion); err != nil {
			return nil, fmt.Errorf("scan public copy status: %w", err)
		}
		if st.LatestVersionID != "" {
			st.UpdateAvailable = true
		}
		out[id] = st
	}
	return out, rows.Err()
}

func requireCopyUpdate(ctx context.Context, q queryer, kind, id, version string, revision int64) (usecase.PublicVersion, error) {
	state, err := copyState(ctx, q, kind, id)
	if err != nil {
		return usecase.PublicVersion{}, err
	}
	if state.Revision != revision || state.Update == nil || state.Update.ID != version {
		return usecase.PublicVersion{}, apperr.ErrConfirmationExpired
	}
	return *state.Update, nil
}

func (s *Store) UpdatePublicCopy(ctx context.Context, kind, id, version string, revision int64) error {
	return s.withImmediateTx(ctx, func(q queryer) error {
		next, err := requireCopyUpdate(ctx, q, kind, id, version, revision)
		if err != nil {
			return err
		}
		switch kind {
		case "skill":
			files, err := json.Marshal(next.Files)
			if err != nil {
				return fmt.Errorf("encode copied Skill files: %w", err)
			}
			source, err := json.Marshal(map[string]string{"kind": "public", "publicationId": version})
			if err != nil {
				return fmt.Errorf("encode copied Skill provenance: %w", err)
			}
			_, err = q.ExecContext(ctx, `UPDATE skills SET directory=?,digest=?,content=?,source_json=?,revision=revision+1,public_copy_version=? WHERE id=?`, next.Skill.Directory, next.Skill.Digest, files, string(source), version, id)
			if err != nil {
				return mapStorageError("update Skill copy", err)
			}
			return nil
		case "instruction":
			_, err = q.ExecContext(ctx, `UPDATE instructions SET agent=?,content=?,revision=revision+1,public_copy_version=? WHERE id=?`, next.Instruction.Agent, next.Instruction.Content, version, id)
			if err != nil {
				return mapStorageError("update instruction copy", err)
			}
			return nil
		case "plugin":
			source := *next.Plugin
			source.ID, source.Revision = id, revision+1
			raw, err := json.Marshal(source)
			if err != nil {
				return fmt.Errorf("encode copied Plugin: %w", err)
			}
			_, err = q.ExecContext(ctx, `UPDATE plugin_sources SET agent=?,revision=?,document=?,public_copy_version=? WHERE id=?`, source.Agent, source.Revision, string(raw), version, id)
			if err != nil {
				return mapStorageError("update Plugin copy", err)
			}
			return nil
		}
		return apperr.ErrInvalid
	})
}
