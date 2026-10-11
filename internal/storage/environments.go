package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

type DependencyMapping struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type Environment struct {
	Name         string              `json:"name"`
	Image        string              `json:"image"`
	Dependencies []DependencyMapping `json:"dependencies"`
	UpdatedAt    string              `json:"updatedAt"`
}

type EnvironmentAdmission struct {
	Image        string `json:"image"`
	RuntimeImage string `json:"runtimeImage"`
	Passed       bool   `json:"passed"`
	Reason       string `json:"reason"`
	CheckedAt    string `json:"checkedAt"`
}

func scanEnvironment(row interface{ Scan(...any) error }) (Environment, error) {
	var e Environment
	var deps string
	if err := row.Scan(&e.Name, &e.Image, &deps, &e.UpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return e, fmt.Errorf("get environment: %w", ErrNotFound)
		}
		return e, fmt.Errorf("read environment: %w", err)
	}
	if err := json.Unmarshal([]byte(deps), &e.Dependencies); err != nil {
		return e, fmt.Errorf("read dependencies: %w", err)
	}
	return e, nil
}

func (s *Store) GetEnvironment(ctx context.Context, name string) (Environment, error) {
	return scanEnvironment(s.db.QueryRowContext(ctx, `SELECT name,image,dependencies,updated_at FROM environments WHERE name=?`, name))
}

func (s *Store) ListEnvironments(ctx context.Context) ([]Environment, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name,image,dependencies,updated_at FROM environments ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list environments: %w", err)
	}
	defer rows.Close()
	result := []Environment{}
	for rows.Next() {
		e, err := scanEnvironment(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list environments rows: %w", err)
	}
	return result, nil
}

// Failed admission persists the result but never changes the registered name.
func (s *Store) SaveEnvironmentAdmission(ctx context.Context, e Environment, a EnvironmentAdmission) error {
	deps, err := json.Marshal(e.Dependencies)
	if err != nil {
		return fmt.Errorf("encode dependencies: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin environment admission: %w", err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO environment_admissions(image,runtime_image,passed,reason) VALUES(?,?,?,?) ON CONFLICT(image,runtime_image) DO UPDATE SET passed=excluded.passed,reason=excluded.reason,checked_at=datetime('now')`, a.Image, a.RuntimeImage, a.Passed, a.Reason); err != nil {
		return fmt.Errorf("save admission: %w", err)
	}
	if a.Passed {
		if _, err = tx.ExecContext(ctx, `INSERT INTO environments(name,image,dependencies) VALUES(?,?,?) ON CONFLICT(name) DO UPDATE SET image=excluded.image,dependencies=excluded.dependencies,updated_at=datetime('now')`, e.Name, e.Image, string(deps)); err != nil {
			return fmt.Errorf("register environment: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit environment admission: %w", err)
	}
	return nil
}

func (s *Store) GetEnvironmentAdmission(ctx context.Context, image, runtimeImage string) (EnvironmentAdmission, error) {
	a := EnvironmentAdmission{Image: image, RuntimeImage: runtimeImage}
	err := s.db.QueryRowContext(ctx, `SELECT passed,reason,checked_at FROM environment_admissions WHERE image=? AND runtime_image=?`, image, runtimeImage).Scan(&a.Passed, &a.Reason, &a.CheckedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return a, fmt.Errorf("get admission: %w", ErrNotFound)
	}
	if err != nil {
		return a, fmt.Errorf("get admission: %w", err)
	}
	return a, nil
}
func (s *Store) ListEnvironmentAdmissions(ctx context.Context, image string) ([]EnvironmentAdmission, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT image,runtime_image,passed,reason,checked_at FROM environment_admissions WHERE image=? ORDER BY runtime_image`, image)
	if err != nil {
		return nil, fmt.Errorf("list environment admissions: %w", err)
	}
	defer rows.Close()
	result := []EnvironmentAdmission{}
	for rows.Next() {
		var a EnvironmentAdmission
		if err := rows.Scan(&a.Image, &a.RuntimeImage, &a.Passed, &a.Reason, &a.CheckedAt); err != nil {
			return nil, fmt.Errorf("read admission: %w", err)
		}
		result = append(result, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list admission rows: %w", err)
	}
	return result, nil
}
