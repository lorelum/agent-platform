package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lorelum/agent-platform/internal/workerimage"
)

// ResidentCombination is registered only after the complete set has passed its
// release smoke. Registration is a trusted operator assertion, not a tag probe.
type ResidentCombination struct {
	Base   ResidentImage            `json:"base"`
	Agents map[string]ResidentImage `json:"agents"`
}

type ResidentImage struct {
	Repository string `json:"repository"`
	Tag        string `json:"tag"`
}

// ResidentFacts records evidence, not a runnable split target. Released template
// images are deliberately distinguished from observed running images.
type ResidentFacts struct {
	Image    string `json:"image"`
	Evidence string `json:"evidence"`
}

func (c ResidentCombination) Validate() error {
	if err := workerimage.Validate(c.Base.Repository, c.Base.Tag); err != nil {
		return fmt.Errorf("resident base: %w", err)
	}
	if len(c.Agents) != 1 {
		return fmt.Errorf("resident candidate requires codex only: %w", workerimage.ErrInvalid)
	}
	image, ok := c.Agents["codex"]
	if !ok {
		return fmt.Errorf("resident candidate lacks codex: %w", workerimage.ErrInvalid)
	}
	if err := workerimage.Validate(image.Repository, image.Tag); err != nil {
		return fmt.Errorf("codex asset: %w", err)
	}
	return nil
}

func readResidentCandidate(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (ResidentCombination, error) {
	var raw string
	if err := q.QueryRowContext(ctx, `SELECT combination_json FROM resident_candidate WHERE singleton=1`).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ResidentCombination{}, fmt.Errorf("complete resident candidate unavailable: %w", ErrFrameworkImageUnavailable)
		}
		return ResidentCombination{}, fmt.Errorf("read resident candidate: %w", err)
	}
	var combination ResidentCombination
	if err := json.Unmarshal([]byte(raw), &combination); err != nil {
		return combination, fmt.Errorf("decode resident candidate: %w", err)
	}
	if err := combination.Validate(); err != nil {
		return combination, fmt.Errorf("stored resident candidate: %w", err)
	}
	return combination, nil
}

func (s *Store) GetResidentCandidate(ctx context.Context) (ResidentCombination, error) {
	return readResidentCandidate(ctx, s.db)
}

func (s *Store) SetResidentCandidate(ctx context.Context, combination ResidentCombination) error {
	if err := combination.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	raw, err := json.Marshal(combination)
	if err != nil {
		return fmt.Errorf("encode candidate: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO resident_candidate(singleton,combination_json) VALUES(1,?) ON CONFLICT(singleton) DO UPDATE SET combination_json=excluded.combination_json`, string(raw))
	if err != nil {
		return fmt.Errorf("register complete candidate: %w", err)
	}
	return nil
}

func pinResidentCandidate(ctx context.Context, tx *sql.Tx, c *Container) error {
	if c.Framework != "codex" {
		return requireFrameworkImage(ctx, tx, c.Framework)
	}
	combination, err := readResidentCandidate(ctx, tx)
	if err != nil {
		return err
	}
	refs := K8sRefs{
		Deployment: c.ID, Service: c.ID, ConfigMap: c.ID + "-config",
		VolumeClaims:   map[string]string{"workspace": c.ID + "-workspace", "codex-home": c.ID + "-codex", "paseo-home": c.ID + "-paseo"},
		IdentitySecret: c.ID + "-paseo-identity", Combination: &combination,
		SecretRefs: []string{c.ID + "-ipc"}, Source: "accepted",
	}
	raw, err := json.Marshal(refs)
	if err != nil {
		return fmt.Errorf("encode accepted resident target: %w", err)
	}
	c.K8sRefsJSON = string(raw)
	return nil
}

// AcceptResidentUpdate fixes one entire target and its retry key in the same
// transaction. A replay is resolved before consulting the mutable candidate.
func (s *Store) AcceptResidentUpdate(ctx context.Context, id, key string, revision int64, maintenance bool) (Container, bool, error) {
	if key == "" {
		return Container{}, false, fmt.Errorf("Idempotency-Key required: %w", ErrInvalid)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Container{}, false, fmt.Errorf("begin resident update: %w", err)
	}
	defer tx.Rollback()
	var savedMaintenance bool
	var savedTarget string
	var savedRevision int64
	err = tx.QueryRowContext(ctx, `SELECT maintenance,target_json,revision FROM resident_updates WHERE container_id=? AND idempotency_key=?`, id, key).Scan(&savedMaintenance, &savedTarget, &savedRevision)
	if err == nil {
		if maintenance != savedMaintenance || revision+1 != savedRevision {
			return Container{}, false, fmt.Errorf("update key reused: %w", ErrConflict)
		}
		c, err := scanContainer(tx.QueryRowContext(ctx, containerSelect+` WHERE id=?`, id))
		c.K8sRefsJSON, c.DesiredRevision = savedTarget, savedRevision
		return c, true, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Container{}, false, fmt.Errorf("read resident update key: %w", err)
	}
	c, err := scanContainer(tx.QueryRowContext(ctx, containerSelect+` WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Container{}, false, ErrNotFound
	}
	if err != nil {
		return Container{}, false, fmt.Errorf("read resident for update: %w", err)
	}
	if c.DesiredRevision != revision || (c.Status != "running" && c.Status != "released" && c.Status != "failed") {
		return Container{}, false, fmt.Errorf("resident revision or status changed: %w", ErrConflict)
	}
	var refs K8sRefs
	if err := json.Unmarshal([]byte(c.K8sRefsJSON), &refs); err != nil {
		return Container{}, false, fmt.Errorf("resident facts missing: %w", ErrConflict)
	}
	if !refs.Complete || len(refs.VolumeClaims) == 0 || refs.IdentitySecret == "" {
		return Container{}, false, fmt.Errorf("verified volume roles and identity required: %w", ErrConflict)
	}
	if refs.Combination == nil && (!maintenance || refs.LegacyFacts == nil) {
		return Container{}, false, fmt.Errorf("legacy resident requires fact collection and explicit maintenance switch: %w", ErrConflict)
	}
	combination, err := readResidentCandidate(ctx, tx)
	if err != nil {
		return Container{}, false, err
	}
	refs.Combination = &combination
	raw, err := json.Marshal(refs)
	if err != nil {
		return Container{}, false, fmt.Errorf("encode resident target: %w", err)
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO resident_updates(container_id,idempotency_key,maintenance,target_json,revision) VALUES(?,?,?,?,?)`, id, key, maintenance, string(raw), revision+1); err != nil {
		return Container{}, false, mapStorageError("accept resident update", err)
	}
	_, err = tx.ExecContext(ctx, `UPDATE containers SET k8s_refs_json=?,desired_revision=desired_revision+1,status=CASE WHEN status='failed' THEN 'creating' ELSE status END,failure_reason=NULL,updated_at=datetime('now') WHERE id=? AND desired_revision=?`, string(raw), id, revision)
	if err != nil {
		return Container{}, false, fmt.Errorf("save resident target: %w", err)
	}
	c.K8sRefsJSON = string(raw)
	c.DesiredRevision++
	if c.Status == "failed" {
		c.Status = "creating"
		c.FailureReason = ""
	}
	if err := tx.Commit(); err != nil {
		return Container{}, false, fmt.Errorf("commit resident target: %w", err)
	}
	return c, false, nil
}
