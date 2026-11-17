package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/accounts"
	apperr "github.com/lorelum/agent-platform/internal/apperr"
	skills "github.com/lorelum/agent-platform/internal/assembly/skills"
)

func scanSkill(row rowScanner) (skills.Skill, error) {
	var s skills.Skill
	var source string
	err := row.Scan(&s.ID, &s.Name, &s.Directory, &s.Revision, &s.Digest, &source, &s.Content)
	s.Source = json.RawMessage(source)
	return s, err
}

const skillSelect = `SELECT id,name,directory,revision,digest,source_json,content FROM skills`

func (s *Store) GetSkill(ctx context.Context, id string) (skills.Skill, error) {
	if isPublic(id) {
		p, err := publicVersion(ctx, s.db, id, "skill", true)
		if err != nil {
			return skills.Skill{}, err
		}
		v := *p.Skill
		v.ID, v.Revision = p.ID, p.Version
		v.Content, err = json.Marshal(p.Files)
		return v, err
	}
	if err := checkOwner(ctx, s.db, "skills", id); err != nil {
		return skills.Skill{}, err
	}
	v, err := scanSkill(s.db.QueryRowContext(ctx, skillSelect+` WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		err = apperr.ErrNotFound
	}
	return v, err
}
func (s *Store) ListSkills(ctx context.Context) ([]skills.Skill, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,directory,revision,digest,source_json FROM skills WHERE (?='' OR owner_user_id=?) ORDER BY name,id`, accounts.OwnerID(ctx), accounts.OwnerID(ctx))
	if err != nil {
		return nil, fmt.Errorf("list skills: %w", err)
	}
	defer rows.Close()
	out := []skills.Skill{}
	for rows.Next() {
		var v skills.Skill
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
func (s *Store) SaveSkills(ctx context.Context, values []skills.Skill) ([]skills.Skill, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin skill import: %w", err)
	}
	defer tx.Rollback()
	for i, v := range values {
		var res sql.Result
		if v.Revision == 0 {
			res, err = tx.ExecContext(ctx, `INSERT INTO skills(id,name,directory,revision,digest,source_json,content,owner_user_id) VALUES(?,?,?,1,?,?,?,?)`, v.ID, v.Name, v.Directory, v.Digest, string(v.Source), v.Content, nullableString(accounts.OwnerID(ctx)))
		} else {
			if err := checkOwner(ctx, tx, "skills", v.ID); err != nil {
				return nil, err
			}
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
			return nil, apperr.ErrConflict
		}
		values[i].Revision++
		values[i].Content = nil
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit skill import: %w", err)
	}
	return values, nil
}
func (s *Store) DeleteSkill(ctx context.Context, id string) error {
	if err := checkOwner(ctx, s.db, "skills", id); err != nil {
		return err
	}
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
		return fmt.Errorf("skill is referenced by a template: %w", apperr.ErrConflict)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM skills WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return apperr.ErrNotFound
	}
	return tx.Commit()
}
func scanSkillTemplate(row rowScanner) (skills.SkillTemplate, error) {
	var v skills.SkillTemplate
	var raw string
	err := row.Scan(&v.ID, &v.Name, &v.Revision, &raw)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &v.Members)
	}
	return v, err
}
func (s *Store) ListSkillTemplates(ctx context.Context) ([]skills.SkillTemplate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,revision,members_json FROM skill_templates WHERE (?='' OR owner_user_id=?) ORDER BY name,id`, accounts.OwnerID(ctx), accounts.OwnerID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []skills.SkillTemplate{}
	for rows.Next() {
		v, e := scanSkillTemplate(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *Store) ResolveSkillTemplate(ctx context.Context, id string) (skills.SkillTemplate, []skills.Skill, error) {
	if isPublic(id) {
		v, err := s.GetSkill(ctx, id)
		return skills.SkillTemplate{ID: id, Name: v.Name, Revision: v.Revision, Members: []string{id}}, []skills.Skill{v}, err
	}
	if err := checkOwner(ctx, s.db, "skill_templates", id); err != nil {
		return skills.SkillTemplate{}, nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return skills.SkillTemplate{}, nil, err
	}
	defer tx.Rollback()
	v, err := scanSkillTemplate(tx.QueryRowContext(ctx, `SELECT id,name,revision,members_json FROM skill_templates WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		err = apperr.ErrNotFound
	}
	if err != nil {
		return v, nil, err
	}
	skills := make([]skills.Skill, 0, len(v.Members))
	for _, id := range v.Members {
		skill, e := scanSkill(tx.QueryRowContext(ctx, skillSelect+` WHERE id=?`, id))
		if e != nil {
			return v, nil, fmt.Errorf("template member missing: %w", apperr.ErrConflict)
		}
		skills = append(skills, skill)
	}
	return v, skills, tx.Commit()
}
func (s *Store) SaveSkillTemplate(ctx context.Context, v skills.SkillTemplate, expected int64) (skills.SkillTemplate, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	seen := map[string]bool{}
	for _, id := range v.Members {
		var directory string
		if err := checkOwner(ctx, tx, "skills", id); err != nil {
			return v, err
		}
		if err = tx.QueryRowContext(ctx, `SELECT directory FROM skills WHERE id=?`, id).Scan(&directory); err != nil {
			return v, fmt.Errorf("template member missing: %w", apperr.ErrInvalid)
		}
		if err := skills.CheckTemplateDirectory(seen, directory); err != nil {
			return v, err
		}
	}
	raw, err := json.Marshal(v.Members)
	if err != nil {
		return v, err
	}
	var res sql.Result
	if expected == 0 {
		res, err = tx.ExecContext(ctx, `INSERT INTO skill_templates(id,name,revision,members_json,owner_user_id) VALUES(?,?,1,?,?)`, v.ID, v.Name, string(raw), nullableString(accounts.OwnerID(ctx)))
	} else {
		if err := checkOwner(ctx, tx, "skill_templates", v.ID); err != nil {
			return v, err
		}
		res, err = tx.ExecContext(ctx, `UPDATE skill_templates SET name=?,members_json=?,revision=revision+1 WHERE id=? AND revision=?`, v.Name, string(raw), v.ID, expected)
	}
	if err != nil {
		return v, mapStorageError("save skill template", err)
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return v, apperr.ErrConflict
	}
	v.Revision = expected + 1
	return v, tx.Commit()
}
func (s *Store) DeleteSkillTemplate(ctx context.Context, id string) error {
	if err := checkOwner(ctx, s.db, "skill_templates", id); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM skill_templates WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return apperr.ErrNotFound
	}
	return nil
}

func validateSkillSnapshot(ctx context.Context, tx queryer, snapshot skills.SkillSnapshot) error {
	if isPublic(snapshot.TemplateID) {
		p, err := publicVersion(ctx, tx, snapshot.TemplateID, "skill", true)
		if err != nil {
			return err
		}
		if snapshot.TemplateRevision != p.Version || len(snapshot.Members) != 1 {
			return apperr.ErrConfirmationExpired
		}
		m := snapshot.Members[0]
		if m.ID != p.ID || m.Revision != p.Version || m.Digest != p.Skill.Digest || m.Directory != p.Skill.Directory {
			return apperr.ErrConfirmationExpired
		}
		return nil
	}
	template, err := scanSkillTemplate(tx.QueryRowContext(ctx, `SELECT id,name,revision,members_json FROM skill_templates WHERE id=?`, snapshot.TemplateID))
	if err != nil {
		return fmt.Errorf("template changed; confirm again: %w", apperr.ErrConflict)
	}
	if err := skills.ValidateSnapshotTemplate(snapshot, template); err != nil {
		return err
	}
	for i, m := range snapshot.Members {
		current := skills.Skill{ID: m.ID}
		err := tx.QueryRowContext(ctx, `SELECT revision,digest,directory FROM skills WHERE id=?`, m.ID).Scan(&current.Revision, &current.Digest, &current.Directory)
		if err != nil {
			return fmt.Errorf("skill changed; confirm again: %w", apperr.ErrConflict)
		}
		if err := skills.ValidateSnapshotMember(template.Members[i], m, current); err != nil {
			return err
		}
	}
	return nil
}
func getContainerSkills(ctx context.Context, q queryer, id string) (skills.ContainerSkills, error) {
	state := skills.ContainerSkills{Directories: []string{}}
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
func (s *Store) GetContainerSkills(ctx context.Context, id string) (skills.ContainerSkills, error) {
	return getContainerSkills(ctx, s.db, id)
}
func saveContainerSkills(ctx context.Context, q queryer, id string, state skills.ContainerSkills) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT INTO container_skills(container_id,revision,state_json) VALUES(?,?,?) ON CONFLICT(container_id) DO UPDATE SET revision=excluded.revision,state_json=excluded.state_json`, id, state.Revision, string(raw))
	return err
}

// AcceptContainerSkills validates the exact preview and records write responsibility before IPC.
func (s *Store) AcceptContainerSkills(ctx context.Context, id string, expected, runtimeRevision int64, snapshot skills.SkillSnapshot, state skills.ContainerSkills) error {
	err := s.withImmediateTx(ctx, func(tx queryer) error {
		old, err := getContainerSkills(ctx, tx, id)
		if err != nil {
			return err
		}
		if old.Revision != expected {
			return fmt.Errorf("skills scope changed; confirm again: %w", apperr.ErrConflict)
		}
		var revision int64
		var status string
		if err := tx.QueryRowContext(ctx, `SELECT desired_revision,status FROM containers WHERE id=?`, id).Scan(&revision, &status); err != nil {
			return err
		}
		if revision != runtimeRevision || status != "running" {
			return apperr.ErrConflict
		}
		if err := requireReference(ctx, tx, id, "skill_templates", snapshot.TemplateID); err != nil {
			return err
		}
		for _, member := range snapshot.Members {
			if err := requireReference(ctx, tx, id, "skills", member.ID); err != nil {
				return err
			}
		}
		if err = validateSkillSnapshot(ctx, tx, snapshot); err != nil {
			return err
		}
		state.Revision = expected + 1
		return saveContainerSkills(ctx, tx, id, state)
	})
	if errors.Is(err, errImmediateBusy) {
		return fmt.Errorf("%w: %w", apperr.ErrOperationBusy, err)
	}
	return err
}
func (s *Store) SetContainerSkills(ctx context.Context, id string, state skills.ContainerSkills, expected int64) error {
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
		return apperr.ErrConflict
	}
	return nil
}
func pinInitialSkills(ctx context.Context, tx *sql.Tx, id string, initial *skills.SkillInitialization) error {
	if initial == nil {
		return nil
	}
	if err := requireReference(ctx, tx, id, "skill_templates", initial.Snapshot.TemplateID); err != nil {
		return err
	}
	if err := validateSkillSnapshot(ctx, tx, initial.Snapshot); err != nil {
		return err
	}
	public := map[string]string{}
	for _, member := range initial.Snapshot.Members {
		if isPublic(member.ID) {
			public[member.Directory] = member.ID
		}
	}
	return saveContainerSkills(ctx, tx, id, skills.ContainerSkills{Revision: 1, Directories: []string{}, Initial: initial, PublicVersions: public})
}
