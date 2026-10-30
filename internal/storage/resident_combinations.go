package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lorelum/agent-platform/internal/workerimage"
)

// ResidentCombination is registered only after the complete set has passed its
// release smoke. Registration is a trusted operator assertion, not a tag probe.
type ResidentCombination struct {
	Base   ResidentImage            `json:"base"`
	Agents map[string]ResidentImage `json:"agents"`
	// GHVersion asserts the managed gh entry and directory projection contract
	// passed the complete-combination smoke; absent on old combinations.
	GHVersion string `json:"ghVersion,omitempty"`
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
	if c.GHVersion != "" && c.GHVersion != "2.97.0" {
		return fmt.Errorf("unsupported managed gh version: %w", workerimage.ErrInvalid)
	}
	if err := workerimage.Validate(c.Base.Repository, c.Base.Tag); err != nil {
		return fmt.Errorf("resident base: %w", err)
	}
	if len(c.Agents) == 0 {
		return fmt.Errorf("resident candidate requires at least one agent asset: %w", workerimage.ErrInvalid)
	}
	for name, image := range c.Agents {
		if !workerimage.IsResidentAgent(name) {
			return fmt.Errorf("resident candidate has unknown agent %q: %w", name, workerimage.ErrInvalid)
		}
		if err := workerimage.Validate(image.Repository, image.Tag); err != nil {
			return fmt.Errorf("%s asset: %w", name, err)
		}
	}
	return nil
}

// ForAgents selects one explicit target subset from the complete candidate. The
// candidate must cover every selected agent; selection never invents an image.
func (c ResidentCombination) ForAgents(agents []string) (ResidentCombination, error) {
	if len(agents) == 0 {
		return ResidentCombination{}, fmt.Errorf("resident agent selection is empty: %w", workerimage.ErrInvalid)
	}
	selected := make(map[string]ResidentImage, len(agents))
	for _, name := range agents {
		if !workerimage.IsResidentAgent(name) {
			return ResidentCombination{}, fmt.Errorf("unknown resident agent %q: %w", name, workerimage.ErrInvalid)
		}
		if _, duplicate := selected[name]; duplicate {
			return ResidentCombination{}, fmt.Errorf("duplicate resident agent %q: %w", name, workerimage.ErrInvalid)
		}
		image, ok := c.Agents[name]
		if !ok {
			return ResidentCombination{}, fmt.Errorf("complete candidate lacks %s asset: %w", name, ErrFrameworkImageUnavailable)
		}
		selected[name] = image
	}
	target := ResidentCombination{Base: c.Base, Agents: selected, GHVersion: c.GHVersion}
	if err := target.Validate(); err != nil {
		return ResidentCombination{}, err
	}
	return target, nil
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
	agents := c.ResidentAgents
	if len(agents) == 0 {
		// Legacy storage callers only ever created the Codex resident.
		if c.Framework != "codex" {
			return requireFrameworkImage(ctx, tx, c.Framework)
		}
		agents = []string{"codex"}
	}
	combination, err := readResidentCandidate(ctx, tx)
	if err != nil {
		return err
	}
	target, err := combination.ForAgents(agents)
	if err != nil {
		return err
	}
	claims := map[string]string{"workspace": c.ID + "-workspace", "paseo-home": c.ID + "-paseo"}
	if c.GitHubConfigID != "" && target.GHVersion != "2.97.0" {
		return fmt.Errorf("complete candidate lacks managed gh; explicit complete update required: %w", ErrConflict)
	}
	claims["worker-content"] = c.ID + "-worker-content"
	if _, ok := target.Agents["codex"]; ok {
		claims["codex-home"] = c.ID + "-codex"
	}
	if _, ok := target.Agents["omp"]; ok {
		claims["omp-state"] = c.ID + "-omp-state"
	}
	refs := K8sRefs{
		Deployment: c.ID, Service: c.ID, ConfigMap: c.ID + "-config",
		VolumeClaims:   claims,
		IdentitySecret: c.ID + "-paseo-identity", Combination: &target,
		SecretRefs: []string{c.ID + "-ipc"}, Source: "accepted",
	}
	raw, err := json.Marshal(refs)
	if err != nil {
		return fmt.Errorf("encode accepted resident target: %w", err)
	}
	c.K8sRefsJSON = string(raw)
	return nil
}

// ReplayResidentUpdate checks an accepted operation before callers perform
// external Secret writes. The lifecycle lock serializes this check with acceptance.
func (s *Store) ReplayResidentUpdate(ctx context.Context, id, key string, revision int64, maintenance bool, ompConfigID string) (Container, bool, error) {
	return replayResidentUpdate(ctx, s.db, id, key, revision, maintenance, strings.TrimSpace(ompConfigID))
}

func replayResidentUpdate(ctx context.Context, q queryer, id, key string, revision int64, maintenance bool, ompConfigID string) (Container, bool, error) {
	if key == "" {
		return Container{}, false, fmt.Errorf("Idempotency-Key required: %w", ErrInvalid)
	}
	var savedMaintenance bool
	var savedTarget string
	var savedRevision int64
	var savedOMPConfigID sql.NullString
	err := q.QueryRowContext(ctx, `SELECT maintenance,target_json,revision,request_omp_config_id FROM resident_updates WHERE container_id=? AND idempotency_key=?`, id, key).Scan(&savedMaintenance, &savedTarget, &savedRevision, &savedOMPConfigID)
	if errors.Is(err, sql.ErrNoRows) {
		return Container{}, false, nil
	}
	if err != nil {
		return Container{}, false, fmt.Errorf("read resident update key: %w", err)
	}
	if !savedOMPConfigID.Valid || ompConfigID != savedOMPConfigID.String || maintenance != savedMaintenance || revision+1 != savedRevision {
		return Container{}, false, fmt.Errorf("update key reused: %w", ErrConflict)
	}
	c, err := scanContainer(q.QueryRowContext(ctx, containerSelect+` WHERE id=?`, id))
	c.K8sRefsJSON, c.DesiredRevision = savedTarget, savedRevision
	return c, true, err
}

// AcceptResidentUpdate fixes one target and its retry key in the same
// transaction. The instance's persisted agent set is preserved; omp pins the
// exact accepted OMP snapshot and adopts OMP when the current target lacks it.
// There is no API to remove or arbitrary-switch agents. A replay is resolved
// before consulting the mutable candidate.
func (s *Store) AcceptResidentUpdate(ctx context.Context, id, key string, revision int64, maintenance bool, omp *AppliedOMPInput) (Container, bool, error) {
	if key == "" {
		return Container{}, false, fmt.Errorf("Idempotency-Key required: %w", ErrInvalid)
	}
	if err := validateAppliedOMP(omp); err != nil {
		return Container{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Container{}, false, fmt.Errorf("begin resident update: %w", err)
	}
	defer tx.Rollback()
	ompConfigID := ""
	if omp != nil {
		ompConfigID = strings.TrimSpace(omp.ConfigID)
	}
	if accepted, replay, err := replayResidentUpdate(ctx, tx, id, key, revision, maintenance, ompConfigID); err != nil || replay {
		return accepted, replay, err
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
	selected := []string{"codex"}
	if refs.Combination != nil {
		selected = selected[:0]
		for name := range refs.Combination.Agents {
			selected = append(selected, name)
		}
	}
	if omp != nil {
		found := false
		for _, name := range selected {
			if name == "omp" {
				found = true
				break
			}
		}
		if !found {
			// An explicit ompConfigId is the only way an existing Codex-only
			// worker adopts OMP; it is not a general install/switch API.
			selected = append(selected, "omp")
		}
	}
	combination, err := readResidentCandidate(ctx, tx)
	if err != nil {
		return Container{}, false, err
	}
	target, err := combination.ForAgents(selected)
	if err != nil {
		return Container{}, false, err
	}
	if target.GHVersion == "" {
		var references int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM container_github_configs WHERE container_id=?`, id).Scan(&references); err != nil {
			return Container{}, false, fmt.Errorf("read GitHub selection for target: %w", err)
		}
		if references != 0 {
			return Container{}, false, fmt.Errorf("selected GitHub configuration requires a managed gh target: %w", ErrConflict)
		}
	}
	hasOMP := false
	if _, ok := target.Agents["omp"]; ok {
		hasOMP = true
	}
	if hasOMP && omp == nil {
		var exists int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM container_omp_configs WHERE container_id=?`, id).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return Container{}, false, fmt.Errorf("target includes OMP but no applied configuration; select ompConfigId: %w", ErrInvalid)
		}
		if err != nil {
			return Container{}, false, fmt.Errorf("read applied OMP config: %w", err)
		}
	}
	refs.Combination = &target
	if refs.VolumeClaims == nil {
		refs.VolumeClaims = map[string]string{}
	}
	if hasOMP && refs.VolumeClaims["omp-state"] == "" {
		refs.VolumeClaims["omp-state"] = id + "-omp-state"
	}
	if refs.VolumeClaims["worker-content"] == "" {
		refs.VolumeClaims["worker-content"] = id + "-worker-content"
		refs.WorkerContentPending = true
	}
	raw, err := json.Marshal(refs)
	if err != nil {
		return Container{}, false, fmt.Errorf("encode resident target: %w", err)
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO resident_updates(container_id,idempotency_key,maintenance,target_json,revision,request_omp_config_id) VALUES(?,?,?,?,?,?)`, id, key, maintenance, string(raw), revision+1, ompConfigID); err != nil {
		return Container{}, false, mapStorageError("accept resident update", err)
	}
	if err := pinAppliedOMP(ctx, tx, id, omp); err != nil {
		return Container{}, false, err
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
