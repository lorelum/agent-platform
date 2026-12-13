package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/native/codex"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/support/secretpolicy"
)

var privateTables = []string{"containers", "catalog_profiles", "omp_configs", "github_configs", "lark_configs", "skills", "skill_templates", "instructions", "mcp_sources", "plugin_sources"}

type OwnershipMapping struct {
	Owners   map[string]map[string]string `json:"owners"`
	Catalogs map[string]struct {
		ProfileID        string `json:"profileId"`
		ConfigTOML       string `json:"configTOML"`
		ModelCatalogJSON string `json:"modelCatalogJSON"`
	} `json:"catalogs"`
}
type OwnershipInventory struct {
	Resources map[string][]map[string]string `json:"resources"`
	Workers   []map[string]string            `json:"workers"`
}

func (s *Store) OwnershipInventory(ctx context.Context) (OwnershipInventory, error) {
	out := OwnershipInventory{Resources: map[string][]map[string]string{}, Workers: []map[string]string{}}
	for _, table := range privateTables {
		rows, err := s.db.QueryContext(ctx, "SELECT id,COALESCE(owner_user_id,'') FROM "+table+" ORDER BY id")
		if err != nil {
			return out, fmt.Errorf("inventory resources: %w", err)
		}
		items := []map[string]string{}
		for rows.Next() {
			var id, owner string
			if err := rows.Scan(&id, &owner); err != nil {
				rows.Close()
				return out, err
			}
			items = append(items, map[string]string{"id": id, "ownerUserId": owner})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return out, err
		}
		out.Resources[table] = items
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,status,COALESCE(catalog_profile_id,''),COALESCE(json_extract(k8s_refs_json,'$.configMap'),'') FROM containers ORDER BY id`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, status, profile, cm string
		if err := rows.Scan(&id, &name, &status, &profile, &cm); err != nil {
			return out, err
		}
		out.Workers = append(out.Workers, map[string]string{"id": id, "name": name, "status": status, "profileId": profile, "configMap": cm})
	}
	return out, rows.Err()
}

// MigrateOwnership is offline and all-or-nothing. It never infers an owner or
// reads a mutable source to manufacture an accepted instance catalog.
func (s *Store) MigrateOwnership(ctx context.Context, m OwnershipMapping) error {
	allowed := map[string]bool{}
	for _, table := range privateTables {
		allowed[table] = true
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for table, values := range m.Owners {
		if !allowed[table] {
			return fmt.Errorf("unknown resource table: %w", apperr.ErrInvalid)
		}
		for id, owner := range values {
			result, err := tx.ExecContext(ctx, "UPDATE "+table+" SET owner_user_id=? WHERE id=? AND (owner_user_id IS NULL OR owner_user_id=?) AND EXISTS(SELECT 1 FROM accounts WHERE id=?)", owner, id, owner, owner)
			if err != nil {
				return fmt.Errorf("map private resource: %w", err)
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return fmt.Errorf("mapping must name an existing resource and stable account without transferring ownership: %w", apperr.ErrConflict)
			}
		}
	}
	for id, input := range m.Catalogs {
		if input.ConfigTOML == "" || input.ModelCatalogJSON == "" {
			return fmt.Errorf("original accepted catalog bytes required: %w", apperr.ErrInvalid)
		}
		if err := codex.ValidateCatalogJSON(input.ModelCatalogJSON); err != nil {
			return err
		}
		// Rendered catalogs can exceed profile limits but must fit a ConfigMap.
		if err := secretpolicy.ValidateJSONContentLimit([]byte(input.ModelCatalogJSON), 1<<20); err != nil {
			return err
		}
		raw, err := json.Marshal(codex.Config{ConfigTOML: input.ConfigTOML, ModelCatalogJSON: input.ModelCatalogJSON})
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE containers SET catalog_snapshot_json=? WHERE id=? AND COALESCE(catalog_profile_id,'')=? AND (catalog_snapshot_json IS NULL OR catalog_snapshot_json=?)`, string(raw), id, input.ProfileID, string(raw))
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("catalog binding/accepted bytes differ: %w", apperr.ErrConflict)
		}
	}
	for _, table := range privateTables {
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM "+table+" WHERE owner_user_id IS NULL").Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return fmt.Errorf("%s has %d unresolved owners: %w", table, count, apperr.ErrConflict)
		}
	}
	checks := []string{
		`SELECT count(*) FROM containers c JOIN catalog_profiles r ON r.id=c.catalog_profile_id WHERE c.owner_user_id<>r.owner_user_id`,
		`SELECT count(*) FROM containers WHERE (framework='codex' OR json_extract(k8s_refs_json,'$.combination.agents.codex') IS NOT NULL) AND catalog_snapshot_json IS NULL`,
		`SELECT count(*) FROM skill_templates t,json_each(t.members_json) m LEFT JOIN skills s ON s.id=m.value WHERE s.id IS NULL OR t.owner_user_id<>s.owner_user_id`,
		`SELECT count(*) FROM container_instructions b JOIN containers c ON c.id=b.container_id JOIN instructions r ON r.id=json_extract(b.state_json,'$.snapshot.id') WHERE c.owner_user_id<>r.owner_user_id`,
		`SELECT count(*) FROM container_skills b JOIN containers c ON c.id=b.container_id JOIN skill_templates r ON r.id=json_extract(b.state_json,'$.initial.snapshot.templateId') WHERE c.owner_user_id<>r.owner_user_id`,
		`SELECT count(*) FROM container_skills b JOIN containers c ON c.id=b.container_id,json_each(json_extract(b.state_json,'$.initial.snapshot.members')) member JOIN skills r ON r.id=json_extract(member.value,'$.id') WHERE c.owner_user_id<>r.owner_user_id`,
		`SELECT count(*) FROM container_mcp b JOIN containers c ON c.id=b.container_id,json_each(json_extract(b.document,'$.snapshot.agents')) agent,json_each(agent.value) source JOIN mcp_sources r ON r.id=json_extract(source.value,'$.id') WHERE c.owner_user_id<>r.owner_user_id`,
	}
	for _, binding := range []struct{ table, resource string }{{"container_github_configs", "github_configs"}, {"container_lark_configs", "lark_configs"}, {"container_omp_configs", "omp_configs"}} {
		checks = append(checks, "SELECT count(*) FROM "+binding.table+" b JOIN containers c ON c.id=b.container_id JOIN "+binding.resource+" r ON r.id=b.config_id WHERE c.owner_user_id<>r.owner_user_id")
	}
	for _, query := range checks {
		var count int
		if err := tx.QueryRowContext(ctx, query).Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return fmt.Errorf("unresolved private reference or original catalog: %w", apperr.ErrConflict)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit ownership mapping: %w", err)
	}
	return nil
}
