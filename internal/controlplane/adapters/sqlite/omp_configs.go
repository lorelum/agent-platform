package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	agentconfig "github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	apperr "github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

// OMPConfig is one reusable native OMP configuration profile. models_yaml is
// stored redacted: credential values exist only in the profile's cluster Secret.

// CreateOMPConfig inserts a profile; id/name conflicts map to ErrConflict.
func (s *Store) CreateOMPConfig(ctx context.Context, profile *agentconfig.OMPConfig) error {
	if err := agentconfig.ValidateOMPConfig(profile); err != nil {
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
	_, err = tx.ExecContext(ctx, `INSERT INTO omp_configs(id,name,config_yaml,models_yaml,version,owner_user_id) VALUES(?,?,?,?,?,?)`,
		profile.ID, profile.Name, profile.ConfigYAML, profile.ModelsYAML, profile.Version, nullableString(accounts.OwnerID(ctx)))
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
func (s *Store) UpdateOMPConfig(ctx context.Context, profile *agentconfig.OMPConfig) error {
	if err := checkOwner(ctx, s.db, "omp_configs", profile.ID); err != nil {
		return err
	}
	if err := agentconfig.ValidateOMPConfig(profile); err != nil {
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
		return fmt.Errorf("update omp config %s: %w", profile.ID, apperr.ErrNotFound)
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
	if err := checkOwner(ctx, s.db, "omp_configs", id); err != nil {
		return err
	}
	if err := agentconfig.ValidateOMPConfigID(id); err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `DELETE FROM omp_configs WHERE id=?`, id)
	if err != nil {
		return mapStorageError("delete omp config", err)
	}
	if affected, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("delete omp config rows: %w", err)
	} else if affected == 0 {
		return fmt.Errorf("delete omp config %s: %w", id, apperr.ErrNotFound)
	}
	return nil
}

func (s *Store) GetOMPConfig(ctx context.Context, id string) (agentconfig.OMPConfig, error) {
	if err := agentconfig.ValidateOMPConfigID(id); err != nil {
		return agentconfig.OMPConfig{}, err
	}
	return getOMPConfig(ctx, s.db, id)
}

// Hydrate inside the write transaction: no readback failure may follow a commit.
func getOMPConfig(ctx context.Context, q queryer, id string) (agentconfig.OMPConfig, error) {
	if err := checkOwner(ctx, q, "omp_configs", id); err != nil {
		return agentconfig.OMPConfig{}, err
	}
	var profile agentconfig.OMPConfig
	err := q.QueryRowContext(ctx, `SELECT id,name,config_yaml,models_yaml,version,created_at,updated_at FROM omp_configs WHERE id=?`, id).
		Scan(&profile.ID, &profile.Name, &profile.ConfigYAML, &profile.ModelsYAML, &profile.Version, &profile.CreatedAt, &profile.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return agentconfig.OMPConfig{}, fmt.Errorf("get omp config %s: %w", id, apperr.ErrNotFound)
	}
	if err != nil {
		return agentconfig.OMPConfig{}, fmt.Errorf("get omp config %s: %w", id, err)
	}
	return profile, nil
}

func (s *Store) ListOMPConfigs(ctx context.Context) ([]agentconfig.OMPConfig, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,config_yaml,models_yaml,version,created_at,updated_at FROM omp_configs WHERE (?='' OR owner_user_id=?) ORDER BY name,id`, accounts.OwnerID(ctx), accounts.OwnerID(ctx))
	if err != nil {
		return nil, fmt.Errorf("list omp configs: %w", err)
	}
	defer rows.Close()
	profiles := make([]agentconfig.OMPConfig, 0)
	for rows.Next() {
		var profile agentconfig.OMPConfig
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
func (s *Store) LatestOMPActivationByOperation(ctx context.Context, containerID, operationID string) (agentconfig.CatalogActivationRecord, bool, error) {
	return s.activationByOperation(ctx, containerID, operationID,
		agentconfig.OMPAcceptedAction, agentconfig.OMPActivatedAction, agentconfig.OMPFailedAction)
}

// LatestOMPActivation returns the newest applied-configuration audit event for a
// container (accepted/activated/failed). Ordering mirrors LatestCatalogActivation.
func (s *Store) LatestOMPActivation(ctx context.Context, containerID string) (agentconfig.CatalogActivationRecord, bool, error) {
	var rec agentconfig.CatalogActivationRecord
	err := s.db.QueryRowContext(ctx, `SELECT action, COALESCE(detail_json,''), created_at FROM audit_logs
		WHERE target = ? AND action IN ('`+agentconfig.OMPAcceptedAction+`','`+agentconfig.OMPActivatedAction+`','`+agentconfig.OMPFailedAction+`')
		ORDER BY created_at DESC, rowid DESC LIMIT 1`, "container:"+containerID).
		Scan(&rec.Action, &rec.DetailJSON, &rec.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return agentconfig.CatalogActivationRecord{}, false, nil
	}
	if err != nil {
		return agentconfig.CatalogActivationRecord{}, false, fmt.Errorf("latest omp activation: %w", err)
	}
	return rec, true, nil
}

// GetAppliedOMPConfig reads the instance snapshot without consulting the
// mutable profile.
func (s *Store) GetAppliedOMPConfig(ctx context.Context, containerID string) (agentconfig.AppliedOMPConfig, bool, error) {
	var applied agentconfig.AppliedOMPConfig
	err := s.db.QueryRowContext(ctx, `SELECT container_id,config_id,version,config_yaml,models_yaml,config_sha256,models_sha256,applied_at
        FROM container_omp_configs WHERE container_id=?`, containerID).
		Scan(&applied.ContainerID, &applied.ConfigID, &applied.Version, &applied.ConfigYAML, &applied.ModelsYAML, &applied.ConfigSHA256, &applied.ModelsSHA256, &applied.AppliedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return agentconfig.AppliedOMPConfig{}, false, nil
	}
	if err != nil {
		return agentconfig.AppliedOMPConfig{}, false, fmt.Errorf("get applied omp config: %w", err)
	}
	return applied, true, nil
}

// SetAppliedOMPConfig replaces the instance snapshot. Callers must already have
// written the exact models Secret; this row records the accepted hashes.
func (s *Store) SetAppliedOMPConfig(ctx context.Context, containerID string, input *agentconfig.AppliedOMPInput) error {
	if err := agentconfig.ValidateAppliedOMP(input); err != nil {
		return err
	}
	if err := requireReference(ctx, s.db, containerID, "omp_configs", input.ConfigID); err != nil {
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

func pinAppliedOMP(ctx context.Context, tx *sql.Tx, containerID string, input *agentconfig.AppliedOMPInput) error {
	if input == nil {
		return nil
	}
	if err := agentconfig.ValidateAppliedOMP(input); err != nil {
		return err
	}
	if err := requireReference(ctx, tx, containerID, "omp_configs", input.ConfigID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, appliedOMPUpsert, containerID, input.ConfigID, input.Version, input.ConfigYAML, input.ModelsYAML, input.ConfigSHA256, input.ModelsSHA256); err != nil {
		return mapStorageError("pin applied omp config", err)
	}
	return nil
}
