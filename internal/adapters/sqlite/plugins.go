package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/plugins"
)

func (s *Store) ListPluginSources(ctx context.Context, agent string) ([]plugins.LibrarySource, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT document FROM plugin_sources WHERE agent=? ORDER BY id`, agent)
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
		INSERT INTO plugin_sources(id,agent,revision,document) VALUES(?,?,?,?)
		ON CONFLICT(agent, lower(json_extract(document, '$.url'))) DO UPDATE SET
			revision=plugin_sources.revision+1,
			document=json_set(excluded.document, '$.id', plugin_sources.id, '$.revision', plugin_sources.revision+1)
		RETURNING document`, item.ID, item.Agent, item.Revision, string(raw)).Scan(&raw)
	if err != nil {
		return plugins.LibrarySource{}, mapStorageError("save plugin source", err)
	}
	var saved plugins.LibrarySource
	if err := json.Unmarshal(raw, &saved); err != nil {
		return plugins.LibrarySource{}, err
	}
	return saved, nil
}
func (s *Store) DeletePluginSource(ctx context.Context, id string, revision int64) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM plugin_sources WHERE id=? AND revision=?`, id, revision)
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
	if len(item.Plugins) == 0 {
		return s.DeletePluginSource(ctx, id, revision)
	}
	item.Revision++
	item.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	raw, err := json.Marshal(item)
	if err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `UPDATE plugin_sources SET revision=?,document=? WHERE id=? AND revision=?`, item.Revision, string(raw), id, revision)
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
