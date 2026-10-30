package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Instruction is current library content, never a live binding to a worker.
type Instruction struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Agent    string `json:"agent"`
	Revision int64  `json:"revision"`
	Content  string `json:"content"`
}
type InstructionOperation struct {
	ID       string          `json:"id"`
	Agent    string          `json:"agent"`
	Digest   string          `json:"digest"`
	Clear    bool            `json:"clear"`
	Reload   bool            `json:"reload"`
	Status   string          `json:"status"`
	File     string          `json:"file"`
	Reason   string          `json:"reason,omitempty"`
	Native   json.RawMessage `json:"native,omitempty"`
	Adoption string          `json:"adoption"`
}
type ContainerInstruction struct {
	Revision  int64                `json:"revision"`
	Agent     string               `json:"agent"`
	Initial   bool                 `json:"initial"`
	Snapshot  *Instruction         `json:"snapshot,omitempty"`
	Operation InstructionOperation `json:"operation"`
}

func ValidInstruction(v Instruction) bool {
	return (v.Agent == "codex" || v.Agent == "omp") && strings.TrimSpace(v.Name) != "" && len(v.Name) <= 256 && utf8.ValidString(v.Name) && utf8.ValidString(v.Content) && len(v.Content) <= 64*1024 && !strings.ContainsRune(v.Content, 0)
}
func scanInstruction(row rowScanner) (Instruction, error) {
	var v Instruction
	err := row.Scan(&v.ID, &v.Name, &v.Agent, &v.Revision, &v.Content)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return v, err
}
func (s *Store) GetInstruction(ctx context.Context, id string) (Instruction, error) {
	return scanInstruction(s.db.QueryRowContext(ctx, `SELECT id,name,agent,revision,content FROM instructions WHERE id=?`, id))
}
func (s *Store) ListInstructions(ctx context.Context) ([]Instruction, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,agent,revision,content FROM instructions ORDER BY name,id`)
	if err != nil {
		return nil, fmt.Errorf("list instructions: %w", err)
	}
	defer rows.Close()
	out := []Instruction{}
	for rows.Next() {
		v, e := scanInstruction(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *Store) SaveInstruction(ctx context.Context, v Instruction) (Instruction, error) {
	if !ValidInstruction(v) || v.Revision < 0 {
		return v, ErrInvalid
	}
	var res sql.Result
	var err error
	if v.Revision == 0 {
		res, err = s.db.ExecContext(ctx, `INSERT INTO instructions(id,name,agent,revision,content) VALUES(?,?,?,1,?)`, v.ID, v.Name, v.Agent, v.Content)
	} else {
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
		return v, ErrConflict
	}
	v.Revision++
	return v, nil
}
func (s *Store) DeleteInstruction(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM instructions WHERE id=?`, id)
	if err != nil {
		return fmt.Errorf("delete instruction: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
func getContainerInstruction(ctx context.Context, q queryer, id, agent string) (ContainerInstruction, error) {
	v := ContainerInstruction{Agent: agent}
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
func (s *Store) GetContainerInstruction(ctx context.Context, id, agent string) (ContainerInstruction, error) {
	return getContainerInstruction(ctx, s.db, id, agent)
}
func validateInstruction(ctx context.Context, tx *sql.Tx, v *Instruction) error {
	if v == nil {
		return nil
	}
	current, err := scanInstruction(tx.QueryRowContext(ctx, `SELECT id,name,agent,revision,content FROM instructions WHERE id=?`, v.ID))
	if err != nil || current != *v {
		return fmt.Errorf("instruction changed; confirm again: %w", ErrConflict)
	}
	return nil
}
func saveContainerInstruction(ctx context.Context, q queryer, id string, v ContainerInstruction) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT INTO container_instructions(container_id,agent,revision,state_json) VALUES(?,?,?,?) ON CONFLICT(container_id,agent) DO UPDATE SET revision=excluded.revision,state_json=excluded.state_json`, id, v.Agent, v.Revision, string(raw))
	return err
}

// AcceptInstruction pins exact content and checks both the worker and content within the acceptance transaction.
func (s *Store) AcceptInstruction(ctx context.Context, id string, v ContainerInstruction, runtimeRevision int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	old, err := getContainerInstruction(ctx, tx, id, v.Agent)
	if err != nil {
		return err
	}
	if old.Revision != v.Revision {
		return ErrConflict
	}
	var revision int64
	var status string
	if err = tx.QueryRowContext(ctx, `SELECT desired_revision,status FROM containers WHERE id=?`, id).Scan(&revision, &status); err != nil {
		return err
	}
	if revision != runtimeRevision || status != "running" {
		return ErrConflict
	}
	if err = validateInstruction(ctx, tx, v.Snapshot); err != nil {
		return err
	}
	v.Revision++
	if err = saveContainerInstruction(ctx, tx, id, v); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) SetContainerInstruction(ctx context.Context, id string, v ContainerInstruction) error {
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
		return ErrConflict
	}
	return nil
}
func pinInitialInstructions(ctx context.Context, tx *sql.Tx, id string, values []ContainerInstruction) error {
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
