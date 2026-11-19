package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane"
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

func copyState(ctx context.Context, q queryer, kind, id string) (controlplane.PublicCopy, error) {
	var out controlplane.PublicCopy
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

func (s *Store) CheckPublicCopy(ctx context.Context, kind, id string) (out controlplane.PublicCopy, err error) {
	return copyState(ctx, s.db, kind, id)
}

func requireCopyUpdate(ctx context.Context, q queryer, kind, id, version string, revision int64) (controlplane.PublicVersion, error) {
	state, err := copyState(ctx, q, kind, id)
	if err != nil {
		return controlplane.PublicVersion{}, err
	}
	if state.Revision != revision || state.Update == nil || state.Update.ID != version {
		return controlplane.PublicVersion{}, apperr.ErrConfirmationExpired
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
