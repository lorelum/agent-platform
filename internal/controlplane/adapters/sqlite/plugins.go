package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/assembly/plugins"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

func (s *Store) ListPluginSources(ctx context.Context, agent string) ([]plugins.LibrarySource, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT document FROM plugin_sources WHERE agent=? AND (?='' OR owner_user_id=?) ORDER BY id`, agent, accounts.OwnerID(ctx), accounts.OwnerID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]plugins.LibrarySource, 0)
	for rows.Next() {
		var raw []byte
		var item plugins.LibrarySource
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
func (s *Store) GetPluginSource(ctx context.Context, id string) (plugins.LibrarySource, error) {
	if isPublic(id) {
		p, err := publicVersion(ctx, s.db, id, "plugin", true)
		if err != nil {
			return plugins.LibrarySource{}, err
		}
		v := *p.Plugin
		v.ID, v.Revision = p.ID, p.Version
		return v, nil
	}
	if err := checkOwner(ctx, s.db, "plugin_sources", id); err != nil {
		return plugins.LibrarySource{}, err
	}
	var raw []byte
	var item plugins.LibrarySource
	err := s.db.QueryRowContext(ctx, `SELECT document FROM plugin_sources WHERE id=?`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return item, apperr.ErrNotFound
	}
	if err != nil {
		return item, err
	}
	err = json.Unmarshal(raw, &item)
	return item, err
}
func (s *Store) SavePluginSource(ctx context.Context, item plugins.LibrarySource) (plugins.LibrarySource, error) {
	raw, err := json.Marshal(item)
	if err != nil {
		return plugins.LibrarySource{}, err
	}
	err = s.db.QueryRowContext(ctx, `
		INSERT INTO plugin_sources(id,agent,revision,document,owner_user_id) VALUES(?,?,?,?,?)
		ON CONFLICT(COALESCE(owner_user_id,''), agent, lower(json_extract(document, '$.url'))) WHERE id NOT GLOB 'copy-*' DO UPDATE SET
			revision=plugin_sources.revision+1,
			document=json_set(excluded.document, '$.id', plugin_sources.id, '$.revision', plugin_sources.revision+1)
		RETURNING document`, item.ID, item.Agent, item.Revision, string(raw), nullableString(accounts.OwnerID(ctx))).Scan(&raw)
	if err != nil {
		return plugins.LibrarySource{}, mapStorageError("save plugin source", err)
	}
	var saved plugins.LibrarySource
	if err := json.Unmarshal(raw, &saved); err != nil {
		return plugins.LibrarySource{}, err
	}
	return saved, nil
}
func (s *Store) DeletePluginEntry(ctx context.Context, id, name string, revision int64) error {
	item, err := s.GetPluginSource(ctx, id)
	if err != nil {
		return err
	}
	if item.Revision != revision {
		return apperr.ErrConflict
	}
	index := -1
	for i, p := range item.Plugins {
		if p.Name == name {
			index = i
			break
		}
	}
	if index < 0 {
		return apperr.ErrNotFound
	}
	item.Plugins = append(item.Plugins[:index], item.Plugins[index+1:]...)
	var result sql.Result
	if len(item.Plugins) == 0 {
		result, err = s.db.ExecContext(ctx, `DELETE FROM plugin_sources WHERE id=? AND revision=?`, id, revision)
	} else {
		item.Revision++
		item.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		raw, marshalErr := json.Marshal(item)
		if marshalErr != nil {
			return marshalErr
		}
		result, err = s.db.ExecContext(ctx, `UPDATE plugin_sources SET revision=?,document=? WHERE id=? AND revision=?`, item.Revision, string(raw), id, revision)
	}
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return apperr.ErrConflict
	}
	return nil
}
