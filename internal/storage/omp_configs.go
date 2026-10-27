package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// OMPConfig is one reusable native OMP configuration profile. models_yaml is
// stored redacted: credential values exist only in the profile's cluster Secret.
type OMPConfig struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ConfigYAML string `json:"config_yaml"`
	ModelsYAML string `json:"models_yaml"`
	Version    int64  `json:"version"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
}

// AppliedOMPConfig is the immutable content snapshot fixed for one instance.
// Plaintext models content is never stored here.
type AppliedOMPConfig struct {
	ContainerID  string `json:"container_id"`
	ConfigID     string `json:"config_id"`
	Version      int64  `json:"version"`
	ConfigYAML   string `json:"config_yaml"`
	ModelsYAML   string `json:"models_yaml"`
	ConfigSHA256 string `json:"config_sha256"`
	ModelsSHA256 string `json:"models_sha256"`
	AppliedAt    string `json:"applied_at"`
}

// AppliedOMPInput is the exact accepted snapshot passed into create/update
// transactions. Hashes cover the exact projected bytes (models plaintext).
type AppliedOMPInput struct {
	ConfigID     string
	Version      int64
	ConfigYAML   string
	ModelsYAML   string
	ConfigSHA256 string
	ModelsSHA256 string
}

const (
	maxOMPYAMLBytes = 512 << 10
	maxOMPNameLen   = 256
)

var (
	ompConfigIDRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,47}[a-z0-9])?$`)
	sha256HexRe   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ValidateOMPConfigID enforces the DNS-label shape used to derive Secret names.
func ValidateOMPConfigID(id string) error {
	if !ompConfigIDRe.MatchString(id) {
		return fmt.Errorf("%w: OMP config id must match ^[a-z0-9]([a-z0-9-]{0,47}[a-z0-9])?$", ErrInvalid)
	}
	return nil
}

func validateOMPYAML(what, raw string) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("%w: %s is empty", ErrInvalid, what)
	}
	if len(raw) > maxOMPYAMLBytes {
		return fmt.Errorf("%w: %s exceeds %d bytes", ErrInvalid, what, maxOMPYAMLBytes)
	}
	if strings.ContainsRune(raw, 0) {
		return fmt.Errorf("%w: %s contains NUL", ErrInvalid, what)
	}
	return nil
}

func validateOMPConfig(profile *OMPConfig) error {
	if profile == nil {
		return fmt.Errorf("%w: nil OMP config", ErrInvalid)
	}
	if err := ValidateOMPConfigID(profile.ID); err != nil {
		return err
	}
	if strings.TrimSpace(profile.Name) == "" || len(profile.Name) > maxOMPNameLen {
		return fmt.Errorf("%w: OMP config name is empty or too long", ErrInvalid)
	}
	if err := validateOMPYAML("config.yml", profile.ConfigYAML); err != nil {
		return err
	}
	return validateOMPYAML("models.yml", profile.ModelsYAML)
}

func validateAppliedOMP(input *AppliedOMPInput) error {
	if input == nil {
		return nil
	}
	if err := ValidateOMPConfigID(input.ConfigID); err != nil {
		return err
	}
	if input.Version < 1 {
		return fmt.Errorf("%w: applied OMP version must be positive", ErrInvalid)
	}
	if err := validateOMPYAML("config.yml", input.ConfigYAML); err != nil {
		return err
	}
	if err := validateOMPYAML("models.yml", input.ModelsYAML); err != nil {
		return err
	}
	if !sha256HexRe.MatchString(input.ConfigSHA256) || !sha256HexRe.MatchString(input.ModelsSHA256) {
		return fmt.Errorf("%w: applied OMP hashes must be lowercase SHA-256 hex", ErrInvalid)
	}
	return nil
}

// HashOMPContent returns the lowercase SHA-256 of exact bytes.
func HashOMPContent(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// CreateOMPConfig inserts a profile; id/name conflicts map to ErrConflict.
func (s *Store) CreateOMPConfig(ctx context.Context, profile *OMPConfig) error {
	if err := validateOMPConfig(profile); err != nil {
		return err
	}
	if profile.Version == 0 {
		profile.Version = 1
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin omp config create: %w", err)
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO omp_configs(id,name,config_yaml,models_yaml,version) VALUES(?,?,?,?,?)`,
		profile.ID, profile.Name, profile.ConfigYAML, profile.ModelsYAML, profile.Version)
	if err != nil {
		return mapStorageError("create omp config", err)
	}
	stored, err := getOMPConfig(ctx, tx, profile.ID)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit omp config create: %w", err)
	}
	*profile = stored
	return nil
}

// UpdateOMPConfig replaces editable content and increments the version. A
// version change is the save boundary: already applied instance snapshots never
// observe it.
func (s *Store) UpdateOMPConfig(ctx context.Context, profile *OMPConfig) error {
	if err := validateOMPConfig(profile); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin omp config update: %w", err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE omp_configs SET name=?,config_yaml=?,models_yaml=?,version=version+1,updated_at=datetime('now') WHERE id=?`,
		profile.Name, profile.ConfigYAML, profile.ModelsYAML, profile.ID)
	if err != nil {
		return mapStorageError("update omp config", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("update omp config rows: %w", err)
	} else if affected == 0 {
		return fmt.Errorf("update omp config %s: %w", profile.ID, ErrNotFound)
	}
	stored, err := getOMPConfig(ctx, tx, profile.ID)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit omp config update: %w", err)
	}
	*profile = stored
	return nil
}

// DeleteOMPConfig removes a profile. Profiles referenced by an instance snapshot
// (including released instances) conflict; shared profiles are never removed by
// container purge.
func (s *Store) DeleteOMPConfig(ctx context.Context, id string) error {
	if err := ValidateOMPConfigID(id); err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `DELETE FROM omp_configs WHERE id=?`, id)
	if err != nil {
		return mapStorageError("delete omp config", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("delete omp config rows: %w", err)
	} else if affected == 0 {
		return fmt.Errorf("delete omp config %s: %w", id, ErrNotFound)
	}
	return nil
}

func (s *Store) GetOMPConfig(ctx context.Context, id string) (OMPConfig, error) {
	if err := ValidateOMPConfigID(id); err != nil {
		return OMPConfig{}, err
	}
	return getOMPConfig(ctx, s.db, id)
}

// Hydrate inside the write transaction: no readback failure may follow a commit.
func getOMPConfig(ctx context.Context, q queryer, id string) (OMPConfig, error) {
	var profile OMPConfig
	err := q.QueryRowContext(ctx, `SELECT id,name,config_yaml,models_yaml,version,created_at,updated_at FROM omp_configs WHERE id=?`, id).
		Scan(&profile.ID, &profile.Name, &profile.ConfigYAML, &profile.ModelsYAML, &profile.Version, &profile.CreatedAt, &profile.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return OMPConfig{}, fmt.Errorf("get omp config %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return OMPConfig{}, fmt.Errorf("get omp config %s: %w", id, err)
	}
	return profile, nil
}

func (s *Store) ListOMPConfigs(ctx context.Context) ([]OMPConfig, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,config_yaml,models_yaml,version,created_at,updated_at FROM omp_configs ORDER BY name,id`)
	if err != nil {
		return nil, fmt.Errorf("list omp configs: %w", err)
	}
	defer rows.Close()
	profiles := make([]OMPConfig, 0)
	for rows.Next() {
		var profile OMPConfig
		if err := rows.Scan(&profile.ID, &profile.Name, &profile.ConfigYAML, &profile.ModelsYAML, &profile.Version, &profile.CreatedAt, &profile.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan omp config: %w", err)
		}
		profiles = append(profiles, profile)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list omp configs rows: %w", err)
	}
	return profiles, nil
}

// LatestOMPActivationByOperation returns only the audit chain carrying the exact
// operationId; an unknown id must not fall back to another operation window.
func (s *Store) LatestOMPActivationByOperation(ctx context.Context, containerID, operationID string) (CatalogActivationRecord, bool, error) {
	return s.activationByOperation(ctx, containerID, operationID,
		"container.omp.accepted", "container.omp.activated", "container.omp.failed")
}

// LatestOMPActivation returns the newest applied-configuration audit event for a
// container (accepted/activated/failed). Ordering mirrors LatestCatalogActivation.
func (s *Store) LatestOMPActivation(ctx context.Context, containerID string) (CatalogActivationRecord, bool, error) {
	var rec CatalogActivationRecord
	err := s.db.QueryRowContext(ctx, `SELECT action, COALESCE(detail_json,''), created_at FROM audit_logs
		WHERE target = ? AND action IN ('container.omp.accepted','container.omp.activated','container.omp.failed')
		ORDER BY created_at DESC, rowid DESC LIMIT 1`, "container:"+containerID).
		Scan(&rec.Action, &rec.DetailJSON, &rec.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return CatalogActivationRecord{}, false, nil
	}
	if err != nil {
		return CatalogActivationRecord{}, false, fmt.Errorf("latest omp activation: %w", err)
	}
	return rec, true, nil
}

// GetAppliedOMPConfig reads the instance snapshot without consulting the
// mutable profile.
func (s *Store) GetAppliedOMPConfig(ctx context.Context, containerID string) (AppliedOMPConfig, bool, error) {
	var applied AppliedOMPConfig
	err := s.db.QueryRowContext(ctx, `SELECT container_id,config_id,version,config_yaml,models_yaml,config_sha256,models_sha256,applied_at
        FROM container_omp_configs WHERE container_id=?`, containerID).
		Scan(&applied.ContainerID, &applied.ConfigID, &applied.Version, &applied.ConfigYAML, &applied.ModelsYAML, &applied.ConfigSHA256, &applied.ModelsSHA256, &applied.AppliedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return AppliedOMPConfig{}, false, nil
	}
	if err != nil {
		return AppliedOMPConfig{}, false, fmt.Errorf("get applied omp config: %w", err)
	}
	return applied, true, nil
}

// SetAppliedOMPConfig replaces the instance snapshot. Callers must already have
// written the exact models Secret; this row records the accepted hashes.
func (s *Store) SetAppliedOMPConfig(ctx context.Context, containerID string, input *AppliedOMPInput) error {
	if err := validateAppliedOMP(input); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, appliedOMPUpsert, containerID, input.ConfigID, input.Version, input.ConfigYAML, input.ModelsYAML, input.ConfigSHA256, input.ModelsSHA256)
	if err != nil {
		return mapStorageError("set applied omp config", err)
	}
	return nil
}

const appliedOMPUpsert = `INSERT INTO container_omp_configs(container_id,config_id,version,config_yaml,models_yaml,config_sha256,models_sha256)
VALUES(?,?,?,?,?,?,?)
ON CONFLICT(container_id) DO UPDATE SET
    config_id=excluded.config_id, version=excluded.version, config_yaml=excluded.config_yaml,
    models_yaml=excluded.models_yaml, config_sha256=excluded.config_sha256,
    models_sha256=excluded.models_sha256, applied_at=datetime('now'), updated_at=datetime('now')`

func pinAppliedOMP(ctx context.Context, tx *sql.Tx, containerID string, input *AppliedOMPInput) error {
	if input == nil {
		return nil
	}
	if err := validateAppliedOMP(input); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, appliedOMPUpsert, containerID, input.ConfigID, input.Version, input.ConfigYAML, input.ModelsYAML, input.ConfigSHA256, input.ModelsSHA256); err != nil {
		return mapStorageError("pin applied omp config", err)
	}
	return nil
}
