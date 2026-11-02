package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/mcp"
)

func (s *Store) ListMCPSources(ctx context.Context) ([]mcp.Source, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT document,secret_digest FROM mcp_sources ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list MCP sources: %w", err)
	}
	defer rows.Close()
	out := []mcp.Source{}
	for rows.Next() {
		var b, digest string
		if err := rows.Scan(&b, &digest); err != nil {
			return nil, fmt.Errorf("read MCP source: %w", err)
		}
		var v mcp.Source
		if err := json.Unmarshal([]byte(b), &v); err != nil {
			return nil, fmt.Errorf("decode MCP source: %w", err)
		}
		v.SecretDigest = digest
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *Store) GetMCPSource(ctx context.Context, id string) (mcp.Source, error) {
	var b, digest string
	err := s.db.QueryRowContext(ctx, `SELECT document,secret_digest FROM mcp_sources WHERE id=?`, id).Scan(&b, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return mcp.Source{}, apperr.ErrNotFound
	}
	if err != nil {
		return mcp.Source{}, fmt.Errorf("get MCP source: %w", err)
	}
	var v mcp.Source
	if err := json.Unmarshal([]byte(b), &v); err != nil {
		return v, fmt.Errorf("decode MCP source: %w", err)
	}
	v.SecretDigest = digest
	return v, nil
}
func (s *Store) SaveMCPSource(ctx context.Context, v mcp.Source) (mcp.Source, error) {
	expected := v.Revision
	v.Revision++
	b, err := json.Marshal(v)
	if err != nil {
		return v, fmt.Errorf("encode MCP source: %w", err)
	}
	var result sql.Result
	if expected == 0 {
		result, err = s.db.ExecContext(ctx, `INSERT INTO mcp_sources(id,revision,secret_digest,document) VALUES(?,?,?,?)`, v.ID, v.Revision, v.SecretDigest, string(b))
	} else {
		result, err = s.db.ExecContext(ctx, `UPDATE mcp_sources SET revision=?,secret_digest=?,document=? WHERE id=? AND revision=?`, v.Revision, v.SecretDigest, string(b), v.ID, expected)
	}
	if err != nil {
		return v, mapStorageError("save MCP source", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return v, fmt.Errorf("MCP source affected rows: %w", err)
	}
	if changed != 1 {
		return v, apperr.ErrConflict
	}
	return v, nil
}
func (s *Store) DeleteMCPSource(ctx context.Context, id string, revision int64) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM mcp_sources WHERE id=? AND revision=?`, id, revision)
	if err != nil {
		return fmt.Errorf("delete MCP source: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("MCP delete affected rows: %w", err)
	}
	if changed != 1 {
		return apperr.ErrConflict
	}
	return nil
}
func (s *Store) GetMCPState(ctx context.Context, id string) (mcp.State, error) {
	var b string
	err := s.db.QueryRowContext(ctx, `SELECT document FROM container_mcp WHERE container_id=?`, id).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return mcp.State{Snapshot: mcp.Snapshot{Agents: map[string][]mcp.Source{}, Owned: map[string][]string{}}, Operation: mcp.Operation{Status: "unknown", Agents: []string{}, Delivery: map[string]string{}, Connection: "unknown", Registration: "unknown", Adoption: "unknown"}}, nil
	}
	if err != nil {
		return mcp.State{}, fmt.Errorf("get accepted MCP: %w", err)
	}
	var v mcp.State
	if err := json.Unmarshal([]byte(b), &v); err != nil {
		return v, fmt.Errorf("decode accepted MCP: %w", err)
	}
	return v, nil
}
func pinInitialMCP(ctx context.Context, tx *sql.Tx, id string, state *mcp.State) error {
	if state == nil {
		return nil
	}
	b, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode initial MCP: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO container_mcp(container_id,revision,document) VALUES(?,?,?)`, id, state.Revision, string(b)); err != nil {
		return fmt.Errorf("accept initial MCP: %w", err)
	}
	return nil
}
func (s *Store) AcceptMCP(ctx context.Context, id string, state mcp.State, runtimeRevision int64) error {
	err := s.withImmediateTx(ctx, func(tx queryer) error {
		var revision int64
		var status, capability string
		err := tx.QueryRowContext(ctx, `SELECT desired_revision,status,COALESCE(json_extract(k8s_refs_json,'$.combination.mcpVersion'),'') FROM containers WHERE id=?`, id).Scan(&revision, &status, &capability)
		if err != nil {
			return fmt.Errorf("read MCP target: %w", err)
		}
		if revision != runtimeRevision || status != "running" || capability != "1" {
			return apperr.ErrConflict
		}
		expected := state.Revision
		state.Revision++
		b, err := json.Marshal(state)
		if err != nil {
			return fmt.Errorf("encode accepted MCP: %w", err)
		}
		var result sql.Result
		if expected == 0 {
			result, err = tx.ExecContext(ctx, `INSERT INTO container_mcp(container_id,revision,document) VALUES(?,?,?)`, id, state.Revision, string(b))
		} else {
			result, err = tx.ExecContext(ctx, `UPDATE container_mcp SET revision=?,document=? WHERE container_id=? AND revision=?`, state.Revision, string(b), id, expected)
		}
		if err != nil {
			return mapStorageError("accept MCP", err)
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("MCP acceptance affected rows: %w", err)
		}
		if changed != 1 {
			return apperr.ErrConflict
		}
		return nil
	})
	if errors.Is(err, errImmediateBusy) {
		return fmt.Errorf("%w: %w", apperr.ErrOperationBusy, err)
	}
	return err
}
func (s *Store) SetMCPOperation(ctx context.Context, id, operationID string, op mcp.Operation) error {
	b, err := json.Marshal(op)
	if err != nil {
		return fmt.Errorf("encode MCP operation: %w", err)
	}
	result, err := s.db.ExecContext(ctx, `UPDATE container_mcp SET document=json_set(document,'$.operation',json(?)) WHERE container_id=? AND json_extract(document,'$.operation.id')=?`, string(b), id, operationID)
	if err != nil {
		return fmt.Errorf("save MCP operation: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("MCP operation affected rows: %w", err)
	}
	if changed != 1 {
		return apperr.ErrConflict
	}
	return nil
}
func (s *Store) RecoverMCPOperations(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE container_mcp SET document=json_set(document,'$.operation.status','unknown','$.operation.reason','control-plane-result-unconfirmed') WHERE json_extract(document,'$.operation.status') IN ('accepted','dispatched') AND container_id IN (SELECT id FROM containers WHERE status <> 'creating')`)
	if err != nil {
		return fmt.Errorf("recover MCP operation accounting: %w", err)
	}
	return nil
}
