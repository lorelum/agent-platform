package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

type Skill struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Directory string          `json:"directory"`
	Revision  int64           `json:"revision"`
	Digest    string          `json:"digest"`
	Source    json.RawMessage `json:"source"`
	Content   []byte          `json:"-"`
}
type SkillTemplate struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Revision int64    `json:"revision"`
	Members  []string `json:"members"`
}
type SkillMember struct {
	ID        string `json:"id"`
	Directory string `json:"directory"`
	Revision  int64  `json:"revision"`
	Digest    string `json:"digest"`
}
type SkillSnapshot struct {
	TemplateID       string        `json:"templateId"`
	TemplateRevision int64         `json:"templateRevision"`
	Members          []SkillMember `json:"members"`
	Digest           string        `json:"digest"`
	Package          string        `json:"-"`
}
type SkillOutcome struct {
	Directory string `json:"directory"`
	Action    string `json:"action"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
}
type SkillOperation struct {
	ID     string          `json:"id"`
	Digest string          `json:"digest"`
	Status string          `json:"status"`
	Reload bool            `json:"reload"`
	Items  []SkillOutcome  `json:"items"`
	Native json.RawMessage `json:"native,omitempty"`
	Reason string          `json:"reason,omitempty"`
}
type SkillInitialization struct {
	Snapshot SkillSnapshot `json:"snapshot"`
	ID       string        `json:"id"`
	Status   string        `json:"status"`
	Package  string        `json:"package,omitempty"`
}
type ContainerSkills struct {
	Revision    int64                `json:"revision"`
	Directories []string             `json:"directories"`
	Initial     *SkillInitialization `json:"initial,omitempty"`
	Operation   *SkillOperation      `json:"operation,omitempty"`
}

func scanSkill(row rowScanner) (Skill, error) {
	var s Skill
	var source string
	err := row.Scan(&s.ID, &s.Name, &s.Directory, &s.Revision, &s.Digest, &source, &s.Content)
	s.Source = json.RawMessage(source)
	return s, err
}

const skillSelect = `SELECT id,name,directory,revision,digest,source_json,content FROM skills`

func (s *Store) GetSkill(ctx context.Context, id string) (Skill, error) {
	v, err := scanSkill(s.db.QueryRowContext(ctx, skillSelect+` WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return v, err
}
func (s *Store) ListSkills(ctx context.Context) ([]Skill, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,directory,revision,digest,source_json FROM skills ORDER BY name,id`)
	if err != nil {
		return nil, fmt.Errorf("list skills: %w", err)
	}
	defer rows.Close()
	out := []Skill{}
	for rows.Next() {
		var v Skill
		var source string
		e := rows.Scan(&v.ID, &v.Name, &v.Directory, &v.Revision, &v.Digest, &source)
		if e != nil {
			return nil, e
		}
		v.Source = json.RawMessage(source)
		out = append(out, v)
	}
	return out, rows.Err()
}

// SaveSkills replaces the selected current contents atomically, including revision checks.
func (s *Store) SaveSkills(ctx context.Context, values []Skill) ([]Skill, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin skill import: %w", err)
	}
	defer tx.Rollback()
	for i, v := range values {
		var res sql.Result
		if v.Revision == 0 {
			res, err = tx.ExecContext(ctx, `INSERT INTO skills(id,name,directory,revision,digest,source_json,content) VALUES(?,?,?,1,?,?,?)`, v.ID, v.Name, v.Directory, v.Digest, string(v.Source), v.Content)
		} else {
			res, err = tx.ExecContext(ctx, `UPDATE skills SET name=?,digest=?,source_json=?,content=?,revision=revision+1 WHERE id=? AND revision=? AND directory=?`, v.Name, v.Digest, string(v.Source), v.Content, v.ID, v.Revision, v.Directory)
		}
		if err != nil {
			return nil, mapStorageError("import skills", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n != 1 {
			return nil, ErrConflict
		}
		values[i].Revision++
		values[i].Content = nil
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit skill import: %w", err)
	}
	return values, nil
}
func (s *Store) RenameSkill(ctx context.Context, id, name string, revision int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE skills SET name=?,revision=revision+1 WHERE id=? AND revision=?`, name, id, revision)
	if err != nil {
		return fmt.Errorf("rename skill: %w", err)
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		err = ErrConflict
	}
	return err
}
func (s *Store) DeleteSkill(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var count int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM skill_templates,json_each(skill_templates.members_json) WHERE json_each.value=?`, id).Scan(&count); err != nil {
		return err
	}
	if count != 0 {
		return fmt.Errorf("skill is referenced by a template: %w", ErrConflict)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM skills WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}
func scanSkillTemplate(row rowScanner) (SkillTemplate, error) {
	var v SkillTemplate
	var raw string
	err := row.Scan(&v.ID, &v.Name, &v.Revision, &raw)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &v.Members)
	}
	return v, err
}
func (s *Store) ListSkillTemplates(ctx context.Context) ([]SkillTemplate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,revision,members_json FROM skill_templates ORDER BY name,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SkillTemplate{}
	for rows.Next() {
		v, e := scanSkillTemplate(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *Store) ResolveSkillTemplate(ctx context.Context, id string) (SkillTemplate, []Skill, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SkillTemplate{}, nil, err
	}
	defer tx.Rollback()
	v, err := scanSkillTemplate(tx.QueryRowContext(ctx, `SELECT id,name,revision,members_json FROM skill_templates WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	if err != nil {
		return v, nil, err
	}
	skills := make([]Skill, 0, len(v.Members))
	for _, id := range v.Members {
		skill, e := scanSkill(tx.QueryRowContext(ctx, skillSelect+` WHERE id=?`, id))
		if e != nil {
			return v, nil, fmt.Errorf("template member missing: %w", ErrConflict)
		}
		skills = append(skills, skill)
	}
	return v, skills, tx.Commit()
}
func (s *Store) SaveSkillTemplate(ctx context.Context, v SkillTemplate, expected int64) (SkillTemplate, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	seen := map[string]bool{}
	for _, id := range v.Members {
		var directory string
		if err = tx.QueryRowContext(ctx, `SELECT directory FROM skills WHERE id=?`, id).Scan(&directory); err != nil {
			return v, fmt.Errorf("template member missing: %w", ErrInvalid)
		}
		if seen[directory] {
			return v, fmt.Errorf("duplicate target directory: %w", ErrInvalid)
		}
		seen[directory] = true
	}
	raw, err := json.Marshal(v.Members)
	if err != nil {
		return v, err
	}
	var res sql.Result
	if expected == 0 {
		res, err = tx.ExecContext(ctx, `INSERT INTO skill_templates(id,name,revision,members_json) VALUES(?,?,1,?)`, v.ID, v.Name, string(raw))
	} else {
		res, err = tx.ExecContext(ctx, `UPDATE skill_templates SET name=?,members_json=?,revision=revision+1 WHERE id=? AND revision=?`, v.Name, string(raw), v.ID, expected)
	}
	if err != nil {
		return v, mapStorageError("save skill template", err)
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return v, ErrConflict
	}
	v.Revision = expected + 1
	return v, tx.Commit()
}
func (s *Store) DeleteSkillTemplate(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM skill_templates WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func validateSkillSnapshot(ctx context.Context, tx *sql.Tx, snapshot SkillSnapshot) error {
	template, err := scanSkillTemplate(tx.QueryRowContext(ctx, `SELECT id,name,revision,members_json FROM skill_templates WHERE id=?`, snapshot.TemplateID))
	if err != nil || template.Revision != snapshot.TemplateRevision || len(template.Members) != len(snapshot.Members) {
		return fmt.Errorf("template changed; confirm again: %w", ErrConflict)
	}
	for i, m := range snapshot.Members {
		var revision int64
		var digest, directory string
		err = tx.QueryRowContext(ctx, `SELECT revision,digest,directory FROM skills WHERE id=?`, m.ID).Scan(&revision, &digest, &directory)
		if err != nil || template.Members[i] != m.ID || revision != m.Revision || digest != m.Digest || directory != m.Directory {
			return fmt.Errorf("skill changed; confirm again: %w", ErrConflict)
		}
	}
	return nil
}
func getContainerSkills(ctx context.Context, q queryer, id string) (ContainerSkills, error) {
	state := ContainerSkills{Directories: []string{}}
	var raw string
	err := q.QueryRowContext(ctx, `SELECT revision,state_json FROM container_skills WHERE container_id=?`, id).Scan(&state.Revision, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	err = json.Unmarshal([]byte(raw), &state)
	return state, err
}
func (s *Store) GetContainerSkills(ctx context.Context, id string) (ContainerSkills, error) {
	return getContainerSkills(ctx, s.db, id)
}
func saveContainerSkills(ctx context.Context, q queryer, id string, state ContainerSkills) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT INTO container_skills(container_id,revision,state_json) VALUES(?,?,?) ON CONFLICT(container_id) DO UPDATE SET revision=excluded.revision,state_json=excluded.state_json`, id, state.Revision, string(raw))
	return err
}

// AcceptContainerSkills validates the exact preview and records cleanup responsibility before IPC.
func (s *Store) AcceptContainerSkills(ctx context.Context, id string, expected int64, snapshot SkillSnapshot, state ContainerSkills) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	old, err := getContainerSkills(ctx, tx, id)
	if err != nil {
		return err
	}
	if old.Revision != expected {
		return fmt.Errorf("skills scope changed; confirm again: %w", ErrConflict)
	}
	if err = validateSkillSnapshot(ctx, tx, snapshot); err != nil {
		return err
	}
	state.Revision = expected + 1
	if err = saveContainerSkills(ctx, tx, id, state); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) SetContainerSkills(ctx context.Context, id string, state ContainerSkills, expected int64) error {
	state.Revision = expected + 1
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE container_skills SET revision=?,state_json=? WHERE container_id=? AND revision=?`, state.Revision, string(raw), id, expected)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return ErrConflict
	}
	return nil
}
func pinInitialSkills(ctx context.Context, tx *sql.Tx, id string, initial *SkillInitialization) error {
	if initial == nil {
		return nil
	}
	if err := validateSkillSnapshot(ctx, tx, initial.Snapshot); err != nil {
		return err
	}
	return saveContainerSkills(ctx, tx, id, ContainerSkills{Revision: 1, Directories: []string{}, Initial: initial})
}
