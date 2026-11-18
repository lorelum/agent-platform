package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/accounts"
	"reflect"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/mcp"
)

func (s *Store) ListMCPSources(ctx context.Context) ([]mcp.Source, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT document,secret_digest FROM mcp_sources WHERE (?='' OR owner_user_id=?) ORDER BY id`, accounts.OwnerID(ctx), accounts.OwnerID(ctx))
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
	if isPublic(id) {
		p, err := publicVersion(ctx, s.db, id, "mcp", true)
		if err != nil {
			return mcp.Source{}, err
		}
		v := *p.MCP
		v.ID, v.Revision = p.ID, p.Version
		return v, nil
	}
	if err := checkOwner(ctx, s.db, "mcp_sources", id); err != nil {
		return mcp.Source{}, err
	}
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
	if expected == 0 && v.CopyOf != "" {
		err := s.withImmediateTx(ctx, func(q queryer) error {
			if err := requirePublic(ctx, q, v.CopyOf, "mcp"); err != nil {
				return err
			}
			if _, err := q.ExecContext(ctx, `INSERT INTO mcp_sources(id,revision,secret_digest,document,owner_user_id) VALUES(?,?,?,?,?)`, v.ID, v.Revision, v.SecretDigest, string(b), accounts.OwnerID(ctx)); err != nil {
				return err
			}
			_, err := q.ExecContext(ctx, `INSERT INTO public_resource_copies(kind,private_id,version_id,owner_id) VALUES('mcp',?,?,?)`, v.ID, v.CopyOf, accounts.OwnerID(ctx))
			return err
		})
		return v, err
	}
	var result sql.Result
	if expected == 0 {
		result, err = s.db.ExecContext(ctx, `INSERT INTO mcp_sources(id,revision,secret_digest,document,owner_user_id) VALUES(?,?,?,?,?)`, v.ID, v.Revision, v.SecretDigest, string(b), nullableString(accounts.OwnerID(ctx)))
	} else {
		if err := checkOwner(ctx, s.db, "mcp_sources", v.ID); err != nil {
			return v, err
		}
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
	if err := checkConnectionDeleteOwner(ctx, s.db, "mcp_sources", id); err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `DELETE FROM mcp_sources WHERE id=? AND revision=?`, id, revision)
	if err != nil {
		return fmt.Errorf("delete MCP source: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("MCP delete affected rows: %w", err)
	}
	if changed != 1 {
		var exists bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mcp_sources WHERE id=?)`, id).Scan(&exists); err != nil {
			return fmt.Errorf("read MCP deletion state: %w", err)
		}
		if exists {
			return apperr.ErrConflict
		}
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
	for _, sources := range state.Snapshot.Agents {
		for _, source := range sources {
			if err := requireReference(ctx, tx, id, "mcp_sources", source.ID); err != nil {
				return err
			}
		}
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
func (s *Store) AcceptMCP(ctx context.Context, id string, state mcp.State, runtimeRevision int64, selectedPublic ...string) error {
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
		for _, publication := range selectedPublic {
			if err := requirePublic(ctx, tx, publication, "mcp"); err != nil {
				return err
			}
		}
		var previous mcp.State
		if state.Revision > 0 {
			var document string
			if err := tx.QueryRowContext(ctx, `SELECT document FROM container_mcp WHERE container_id=?`, id).Scan(&document); err != nil {
				return fmt.Errorf("read accepted MCP reference: %w", err)
			}
			if err := json.Unmarshal([]byte(document), &previous); err != nil {
				return fmt.Errorf("decode accepted MCP reference: %w", err)
			}
		}
		for agent, sources := range state.Snapshot.Agents {
			for _, source := range sources {
				retained := false
				for _, accepted := range previous.Snapshot.Agents[agent] {
					if reflect.DeepEqual(source, accepted) {
						retained = true
						break
					}
				}
				// An unchanged accepted snapshot survives source deletion; only a
				// newly accepted reference needs the current private source.
				if !retained {
					if err := requireReference(ctx, tx, id, "mcp_sources", source.ID); err != nil {
						return err
					}
				}
			}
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
