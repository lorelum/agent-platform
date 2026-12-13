package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	instructions "github.com/lorelum/agent-platform/internal/controlplane/assembly/instructions"
	apperr "github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

// Instruction is current library content, never a live binding to a worker.
func scanInstruction(row rowScanner) (instructions.Instruction, error) {
	var v instructions.Instruction
	err := row.Scan(&v.ID, &v.Name, &v.Agent, &v.Revision, &v.Content)
	if errors.Is(err, sql.ErrNoRows) {
		err = apperr.ErrNotFound
	}
	return v, err
}
func (s *Store) GetInstruction(ctx context.Context, id string) (instructions.Instruction, error) {
	if isPublic(id) {
		p, err := publicVersion(ctx, s.db, id, "instruction", true)
		if err != nil {
			return instructions.Instruction{}, err
		}
		v := *p.Instruction
		v.ID, v.Revision = p.ID, p.Version
		return v, nil
	}
	if err := checkOwner(ctx, s.db, "instructions", id); err != nil {
		return instructions.Instruction{}, err
	}
	return scanInstruction(s.db.QueryRowContext(ctx, `SELECT id,name,agent,revision,content FROM instructions WHERE id=?`, id))
}
func (s *Store) ListInstructions(ctx context.Context) ([]instructions.Instruction, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,agent,revision,content FROM instructions WHERE (?='' OR owner_user_id=?) ORDER BY name,id`, accounts.OwnerID(ctx), accounts.OwnerID(ctx))
	if err != nil {
		return nil, fmt.Errorf("list instructions: %w", err)
	}
	defer rows.Close()
	out := []instructions.Instruction{}
	for rows.Next() {
		v, e := scanInstruction(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *Store) SaveInstruction(ctx context.Context, v instructions.Instruction) (instructions.Instruction, error) {
	if !instructions.ValidInstruction(v) || v.Revision < 0 {
		return v, apperr.ErrInvalid
	}
	var res sql.Result
	var err error
	if v.Revision == 0 {
		res, err = s.db.ExecContext(ctx, `INSERT INTO instructions(id,name,agent,revision,content,owner_user_id) VALUES(?,?,?,1,?,?)`, v.ID, v.Name, v.Agent, v.Content, nullableString(accounts.OwnerID(ctx)))
	} else {
		if err := checkOwner(ctx, s.db, "instructions", v.ID); err != nil {
			return v, err
		}
		res, err = s.db.ExecContext(ctx, `UPDATE instructions SET name=?,agent=?,content=?,revision=revision+1 WHERE id=? AND revision=?`, v.Name, v.Agent, v.Content, v.ID, v.Revision)
	}
	if err != nil {
		return v, mapStorageError("save instruction", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return v, err
	}
	if n != 1 {
		return v, apperr.ErrConflict
	}
	v.Revision++
	return v, nil
}
func (s *Store) DeleteInstruction(ctx context.Context, id string) error {
	if err := checkOwner(ctx, s.db, "instructions", id); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM instructions WHERE id=?`, id)
	if err != nil {
		return fmt.Errorf("delete instruction: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return apperr.ErrNotFound
	}
	return nil
}
func getContainerInstruction(ctx context.Context, q queryer, id, agent string) (instructions.ContainerInstruction, error) {
	v := instructions.ContainerInstruction{Agent: agent}
	var raw string
	err := q.QueryRowContext(ctx, `SELECT revision,state_json FROM container_instructions WHERE container_id=? AND agent=?`, id, agent).Scan(&v.Revision, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return v, nil
	}
	if err != nil {
		return v, err
	}
	err = json.Unmarshal([]byte(raw), &v)
	return v, err
}
func (s *Store) GetContainerInstruction(ctx context.Context, id, agent string) (instructions.ContainerInstruction, error) {
	return getContainerInstruction(ctx, s.db, id, agent)
}
func validateInstruction(ctx context.Context, tx queryer, v *instructions.Instruction) error {
	if v == nil {
		return nil
	}
	if isPublic(v.ID) {
		p, err := publicVersion(ctx, tx, v.ID, "instruction", true)
		if err != nil {
			return err
		}
		current := *p.Instruction
		current.ID, current.Revision = p.ID, p.Version
		return instructions.ValidateSnapshot(v, current, true)
	}
	current, err := scanInstruction(tx.QueryRowContext(ctx, `SELECT id,name,agent,revision,content FROM instructions WHERE id=?`, v.ID))
	return instructions.ValidateSnapshot(v, current, err == nil)
}
func saveContainerInstruction(ctx context.Context, q queryer, id string, v instructions.ContainerInstruction) error {
	if v.Snapshot != nil {
		if err := requireReference(ctx, q, id, "instructions", v.Snapshot.ID); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT INTO container_instructions(container_id,agent,revision,state_json) VALUES(?,?,?,?) ON CONFLICT(container_id,agent) DO UPDATE SET revision=excluded.revision,state_json=excluded.state_json`, id, v.Agent, v.Revision, string(raw))
	return err
}

// AcceptInstruction pins exact content and checks both the worker and content within the acceptance transaction.
func (s *Store) AcceptInstruction(ctx context.Context, id string, v instructions.ContainerInstruction, runtimeRevision int64) error {
	err := s.withImmediateTx(ctx, func(tx queryer) error {
		old, err := getContainerInstruction(ctx, tx, id, v.Agent)
		if err != nil {
			return err
		}
		if old.Revision != v.Revision {
			return apperr.ErrConflict
		}
		var revision int64
		var status string
		if err = tx.QueryRowContext(ctx, `SELECT desired_revision,status FROM containers WHERE id=?`, id).Scan(&revision, &status); err != nil {
			return err
		}
		if err := instructions.ValidateAcceptance(old.Revision, v.Revision, revision, runtimeRevision, status); err != nil {
			return err
		}
		if err = validateInstruction(ctx, tx, v.Snapshot); err != nil {
			return err
		}
		v.Revision++
		return saveContainerInstruction(ctx, tx, id, v)
	})
	if errors.Is(err, errImmediateBusy) {
		return fmt.Errorf("%w: %w", apperr.ErrOperationBusy, err)
	}
	return err
}
func (s *Store) SetContainerInstruction(ctx context.Context, id string, v instructions.ContainerInstruction) error {
	expected := v.Revision
	v.Revision++
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE container_instructions SET revision=?,state_json=? WHERE container_id=? AND agent=? AND revision=?`, v.Revision, string(raw), id, v.Agent, expected)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return apperr.ErrConflict
	}
	return nil
}
func pinInitialInstructions(ctx context.Context, tx *sql.Tx, id string, values []instructions.ContainerInstruction) error {
	for _, v := range values {
		if err := validateInstruction(ctx, tx, v.Snapshot); err != nil {
			return err
		}
		v.Revision = 1
		if err := saveContainerInstruction(ctx, tx, id, v); err != nil {
			return err
		}
	}
	return nil
}
