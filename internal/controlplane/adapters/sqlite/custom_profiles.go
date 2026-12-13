package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
)

var _ agentrun.ProfileStore = (*Store)(nil)

const profileName = `COALESCE(NULLIF(d.profile_name,''),d.definition_id)`
const profileSource = `CASE WHEN d.official_version<>'' THEN 'official' WHEN d.runtime_version<>'' THEN 'mine' ELSE 'legacy' END`
const latestProfile = `d.revision=(SELECT max(v.revision) FROM agent_run_definitions v WHERE v.owner_user_id=d.owner_user_id AND v.definition_id=d.definition_id)`
const profileColumns = `SELECT d.definition_id,` + profileName + `,` + profileSource + `,d.revision,d.model,d.thinking_level,d.official_version,d.content_id,
 (SELECT count(*) FROM custom_agent_assignments a JOIN containers c ON c.id=a.worker_id WHERE a.definition_id=d.definition_id AND c.owner_user_id=d.owner_user_id)`
const profileFrom = ` FROM agent_run_definitions d WHERE d.owner_user_id=?`
const profileSelect = profileColumns + `,d.system_instructions,d.runtime_version,d.native_tools,d.tools,d.tool_policies,d.skills,d.mcp_tools` + profileFrom
const profileNotDeleted = `NOT EXISTS (SELECT 1 FROM custom_agent_profile_deletions x WHERE x.owner_user_id=d.owner_user_id AND x.definition_id=d.definition_id)`

func scanProfile(row rowScanner, full bool) (agentrun.Profile, error) {
	var p agentrun.Profile
	fields := []any{&p.ID, &p.Name, &p.Source, &p.Revision, &p.Model, &p.ThinkingLevel, &p.OfficialVersion, &p.ContentID, &p.WorkerCount}
	var nativeTools, tools, policies, skills, mcpTools []byte
	if full {
		fields = append(fields, &p.SystemInstructions, &p.RuntimeVersion, &nativeTools, &tools, &policies, &skills, &mcpTools)
	}
	if err := row.Scan(fields...); err != nil {
		return p, err
	}
	if full {
		if p.RuntimeVersion == customruntime.LegacyVersion {
			b := customruntime.LegacyInventory()
			p.ProfileCapabilities = agentrun.ProfileCapabilities{NativeTools: b.NativeTools, Tools: b.Tools, ToolPolicies: b.ToolPolicies, Skills: map[string]string{customruntime.SkillName: ""}, MCPTools: b.MCPTools}
		} else {
			for _, field := range []struct {
				data []byte
				into any
			}{
				{nativeTools, &p.NativeTools}, {tools, &p.Tools}, {policies, &p.ToolPolicies}, {skills, &p.Skills}, {mcpTools, &p.MCPTools},
			} {
				if err := json.Unmarshal(field.data, field.into); err != nil {
					return p, fmt.Errorf("decode profile capabilities: %w", err)
				}
			}
		}
		p.ProfileCapabilities = p.ProfileCapabilities.Explicit()
	}
	if p.Source == "official" && agentrun.IsOfficialProfileID(p.ID) {
		p.AvailableVersion = agentrun.DailyReportProfile().AvailableVersion
	}
	return p, nil
}

func profilesFromRows(rows *sql.Rows) ([]agentrun.Profile, error) {
	defer rows.Close()
	out := []agentrun.Profile{}
	for rows.Next() {
		p, err := scanProfile(rows, true)
		if err != nil {
			return nil, fmt.Errorf("read profile revision: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) ListProfiles(ctx context.Context, owner, source string) ([]agentrun.ProfileSummary, error) {
	switch source {
	case "", "all", "official", "mine":
	default:
		return nil, fmt.Errorf("invalid profile source: %w", apperr.ErrInvalid)
	}
	rows, err := s.db.QueryContext(ctx, profileColumns+profileFrom+` AND `+latestProfile+` AND `+profileNotDeleted+` ORDER BY d.definition_id`, owner)
	if err != nil {
		return nil, fmt.Errorf("list account profiles: %w", err)
	}
	defer rows.Close()
	// A pre-migration collision stays the owner's legacy definition, never
	// relabeled as official or replaced by the virtual release.
	out := []agentrun.ProfileSummary{}
	hasReserved := false
	for rows.Next() {
		p, err := scanProfile(rows, false)
		if err != nil {
			return nil, fmt.Errorf("read profile summary: %w", err)
		}
		hasReserved = hasReserved || agentrun.IsOfficialProfileID(p.ID)
		if source == "official" && p.Source != "official" || source == "mine" && p.Source == "official" {
			continue
		}
		out = append(out, p.ProfileSummary)
	}
	if !hasReserved && source != "mine" {
		out = append(out, agentrun.DailyReportProfile().ProfileSummary)
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	}
	return out, rows.Err()
}

func readProfile(ctx context.Context, q queryer, owner, id string, revision int64) (agentrun.Profile, error) {
	stmt := profileSelect + ` AND d.definition_id=?`
	args := []any{owner, id}
	if revision == 0 {
		stmt += ` AND ` + profileNotDeleted + ` ORDER BY d.revision DESC LIMIT 1`
	} else {
		stmt += ` AND d.revision=?`
		args = append(args, revision)
	}
	p, err := scanProfile(q.QueryRowContext(ctx, stmt, args...), true)
	if errors.Is(err, sql.ErrNoRows) {
		if revision == 0 && agentrun.IsOfficialProfileID(id) {
			return agentrun.DailyReportProfile(), nil
		}
		return agentrun.Profile{}, fmt.Errorf("profile revision: %w", apperr.ErrNotFound)
	}
	if err != nil {
		return agentrun.Profile{}, fmt.Errorf("read profile: %w", err)
	}
	return p, nil
}

func (s *Store) GetProfile(ctx context.Context, owner, id string, revision int64) (agentrun.Profile, error) {
	return readProfile(ctx, s.db, owner, id, revision)
}

func (s *Store) ProfileVersions(ctx context.Context, owner, id string) ([]agentrun.Profile, error) {
	rows, err := s.db.QueryContext(ctx, profileSelect+` AND d.definition_id=? ORDER BY d.revision DESC`, owner, id)
	if err != nil {
		return nil, fmt.Errorf("list profile revisions: %w", err)
	}
	versions, err := profilesFromRows(rows)
	if err == nil && len(versions) == 0 && !agentrun.IsOfficialProfileID(id) {
		return nil, fmt.Errorf("profile: %w", apperr.ErrNotFound)
	}
	return versions, err
}

func insertProfile(ctx context.Context, q queryer, owner string, p agentrun.Profile) (agentrun.Profile, error) {
	content := agentrun.ProfileContent{Name: p.Name, Model: p.Model, ThinkingLevel: p.ThinkingLevel, SystemInstructions: p.SystemInstructions, ProfileCapabilities: p.ProfileCapabilities}
	d, err := content.DefinitionForVersion(p.ID, p.RuntimeVersion)
	if err != nil {
		return agentrun.Profile{}, err
	}
	if d.RuntimeVersion == customruntime.Version {
		p.Skills = d.Skills
	}
	p.ContentID = d.ContentID()
	values := []any{owner, p.ID, p.Revision, p.Name, p.Model, p.SystemInstructions, p.ContentID, d.RuntimeVersion, p.OfficialVersion, d.ThinkingLevel}
	for _, field := range []any{d.NativeTools, d.Tools, d.ToolPolicies, d.Skills, d.MCPTools} {
		data, err := json.Marshal(field)
		if err != nil {
			return agentrun.Profile{}, fmt.Errorf("encode profile capabilities: %w", err)
		}
		values = append(values, string(data))
	}
	_, err = q.ExecContext(ctx, `INSERT INTO agent_run_definitions(owner_user_id,definition_id,revision,profile_name,model,system_instructions,content_id,runtime_version,official_version,thinking_level,native_tools,tools,tool_policies,skills,mcp_tools)
	VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, values...)
	if err != nil {
		return agentrun.Profile{}, mapStorageError("publish profile revision", err)
	}
	return p, nil
}

func (s *Store) CreateProfile(ctx context.Context, owner, id, preset string, content agentrun.ProfileContent) (agentrun.Profile, error) {
	var p agentrun.Profile
	if agentrun.IsOfficialProfileID(id) {
		return p, fmt.Errorf("reserved official profile ID: %w", apperr.ErrConflict)
	}
	err := s.withImmediateTx(ctx, func(q queryer) error {
		selected := content.ProfileCapabilities
		if preset != "" {
			from, err := readProfile(ctx, q, owner, preset, 0)
			if err != nil {
				return err
			}
			if from.Source != "official" {
				return fmt.Errorf("source is not an official preset: %w", apperr.ErrInvalid)
			}
			if from.RuntimeVersion == customruntime.LegacyVersion {
				// Derivation cannot promote a legacy command-only MCP grant.
				from.MCPTools = nil
			}
			selected = selected.WithDefaults(from.ProfileCapabilities)
		}
		var err error
		p, err = insertProfile(ctx, q, owner, agentrun.Profile{
			ProfileSummary:      agentrun.ProfileSummary{ID: id, Name: content.Name, Source: "mine", Revision: 1, Model: content.Model, ThinkingLevel: content.ThinkingLevel},
			SystemInstructions:  content.SystemInstructions,
			ProfileCapabilities: selected.Explicit(),
			RuntimeVersion:      customruntime.Version,
		})
		return err
	})
	return p, err
}

func (s *Store) PublishProfile(ctx context.Context, owner, id string, base int64, content agentrun.ProfileContent) (agentrun.Profile, error) {
	var p agentrun.Profile
	err := s.withImmediateTx(ctx, func(q queryer) error {
		current, err := readProfile(ctx, q, owner, id, 0)
		if err != nil {
			return err
		}
		if current.Source != "mine" || base != current.Revision {
			return fmt.Errorf("expected current personal revision: %w", apperr.ErrConflict)
		}
		current.Revision++
		current.Name, current.Model, current.SystemInstructions = content.Name, content.Model, content.SystemInstructions
		current.ThinkingLevel = content.ThinkingLevel
		if current.RuntimeVersion == customruntime.LegacyVersion && !content.ProfileCapabilities.Omitted() {
			// Legacy MCP was explicit-command-only. A selection must opt in anew.
			current.MCPTools = nil
			current.RuntimeVersion = customruntime.Version
		}
		current.ProfileCapabilities = content.ProfileCapabilities.WithDefaults(current.ProfileCapabilities)
		p, err = insertProfile(ctx, q, owner, current)
		return err
	})
	return p, err
}

func materializeOfficial(ctx context.Context, q queryer, owner string, current agentrun.Profile) (agentrun.Profile, error) {
	p := agentrun.DailyReportProfile()
	p.Revision, p.WorkerCount, p.OfficialVersion = current.Revision+1, current.WorkerCount, p.AvailableVersion
	return insertProfile(ctx, q, owner, p)
}

func (s *Store) AdoptProfile(ctx context.Context, owner, id, officialVersion string, base int64) (agentrun.Profile, error) {
	var p agentrun.Profile
	err := s.withImmediateTx(ctx, func(q queryer) error {
		current, err := readProfile(ctx, q, owner, id, 0)
		if err != nil {
			return err
		}
		if current.Source != "official" || current.Revision != base || officialVersion == "" || officialVersion != current.AvailableVersion {
			return fmt.Errorf("expected current revision and available official release: %w", apperr.ErrConflict)
		}
		if current.OfficialVersion == officialVersion {
			p = current
			return nil
		}
		p, err = materializeOfficial(ctx, q, owner, current)
		return err
	})
	return p, err
}

func readRuntimeEnabled(ctx context.Context, q queryer, owner, worker string) (bool, error) {
	var enabled bool
	err := q.QueryRowContext(ctx, `SELECT custom_enabled FROM containers WHERE id=? AND owner_user_id=?`, worker, owner).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("Worker: %w", apperr.ErrNotFound)
	}
	if err != nil {
		return false, fmt.Errorf("read Worker runtime: %w", err)
	}
	return enabled, nil
}

func (s *Store) RuntimeEnabled(ctx context.Context, owner, worker string) (bool, error) {
	return readRuntimeEnabled(ctx, s.db, owner, worker)
}

func (s *Store) SetProfileAssignment(ctx context.Context, owner, worker, id string, assigned bool) error {
	return s.withImmediateTx(ctx, func(q queryer) error {
		enabled, err := readRuntimeEnabled(ctx, q, owner, worker)
		if err != nil {
			return err
		}
		p, err := readProfile(ctx, q, owner, id, 0)
		if err != nil {
			return err
		}
		if !assigned {
			_, err := q.ExecContext(ctx, `DELETE FROM custom_agent_assignments WHERE worker_id=? AND definition_id=?`, worker, id)
			return err
		}
		if !enabled {
			var exists bool
			if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM custom_agent_assignments WHERE worker_id=? AND definition_id=?)`, worker, id).Scan(&exists); err != nil {
				return fmt.Errorf("check Worker assignment: %w", err)
			}
			if exists {
				return nil
			}
			return fmt.Errorf("profile assignment requires a Worker created with AP Custom: %w", apperr.ErrConflict)
		}
		if p.Revision == 0 {
			if _, err := materializeOfficial(ctx, q, owner, p); err != nil {
				return err
			}
		}
		_, err = q.ExecContext(ctx, `INSERT INTO custom_agent_assignments(worker_id,definition_id) VALUES(?,?) ON CONFLICT DO NOTHING`, worker, id)
		return err
	})
}

func (s *Store) ProfileAssignments(ctx context.Context, owner, worker, id string) ([]agentrun.Assignment, error) {
	const byWorker = ` AND c.id=? ORDER BY d.definition_id`
	if worker != "" {
		if _, err := s.RuntimeEnabled(ctx, owner, worker); err != nil {
			return nil, err
		}
		return readProfileAssignments(ctx, s.db, byWorker, owner, worker)
	}
	if _, err := s.GetProfile(ctx, owner, id, 0); err != nil {
		return nil, err
	}
	return readProfileAssignments(ctx, s.db, profileAssignmentByProfile, owner, id)
}

const profileAssignmentByProfile = ` AND d.definition_id=? ORDER BY c.name,c.id`

func readProfileAssignments(ctx context.Context, q queryer, clause, owner, filter string) ([]agentrun.Assignment, error) {
	const stmt = `SELECT c.id,c.name,d.definition_id,` + profileName + `,` + profileSource + `,d.revision
	FROM custom_agent_assignments a JOIN containers c ON c.id=a.worker_id
	JOIN agent_run_definitions d ON d.owner_user_id=c.owner_user_id AND d.definition_id=a.definition_id
	WHERE c.owner_user_id=? AND ` + latestProfile + ` AND ` + profileNotDeleted
	rows, err := q.QueryContext(ctx, stmt+clause, owner, filter)
	if err != nil {
		return nil, fmt.Errorf("list Worker assignments: %w", err)
	}
	defer rows.Close()
	out := []agentrun.Assignment{}
	for rows.Next() {
		var a agentrun.Assignment
		if err := rows.Scan(&a.WorkerID, &a.WorkerName, &a.ProfileID, &a.Name, &a.Source, &a.Revision); err != nil {
			return nil, fmt.Errorf("read Worker assignment: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) ProfileDeletionImpact(ctx context.Context, owner, id string) (agentrun.ProfileDeletionImpact, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return agentrun.ProfileDeletionImpact{}, fmt.Errorf("read profile deletion impact: %w", err)
	}
	defer tx.Rollback()
	p, err := deletableProfile(ctx, tx, owner, id)
	if err != nil {
		return agentrun.ProfileDeletionImpact{}, err
	}
	return readProfileDeletionImpact(ctx, tx, owner, p)
}

func deletableProfile(ctx context.Context, q queryer, owner, id string) (agentrun.Profile, error) {
	p, err := readProfile(ctx, q, owner, id, 0)
	if err != nil {
		return p, err
	}
	if p.Source == "official" || agentrun.IsOfficialProfileID(id) {
		return p, fmt.Errorf("official and reserved profile IDs cannot be deleted: %w", apperr.ErrConflict)
	}
	return p, nil
}

func readProfileDeletionImpact(ctx context.Context, q queryer, owner string, p agentrun.Profile) (agentrun.ProfileDeletionImpact, error) {
	impact := agentrun.ProfileDeletionImpact{
		Revision: p.Revision, EventRuleIDs: []string{}, ScheduleIDs: []string{}, ActiveRunIDs: []string{},
	}
	var err error
	impact.Workers, err = readProfileAssignments(ctx, q, profileAssignmentByProfile, owner, p.ID)
	if err != nil {
		return impact, err
	}
	rows, err := q.QueryContext(ctx, `
		SELECT 0 AS kind,id FROM agent_event_rules WHERE owner_user_id=?1 AND definition_id=?2 AND enabled=1
		UNION ALL
		SELECT 1,id FROM agent_schedules WHERE owner_user_id=?1 AND definition_id=?2 AND enabled=1
		UNION ALL
		SELECT 2,id FROM agent_runs WHERE owner_user_id=?1 AND definition_id=?2 AND status IN ('accepted','dispatching','running')
		ORDER BY kind,id`, owner, p.ID)
	if err != nil {
		return impact, fmt.Errorf("read profile deletion dependencies: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind int
		var id string
		if err := rows.Scan(&kind, &id); err != nil {
			return impact, fmt.Errorf("read profile dependency: %w", err)
		}
		switch kind {
		case 0:
			impact.EventRuleIDs = append(impact.EventRuleIDs, id)
		case 1:
			impact.ScheduleIDs = append(impact.ScheduleIDs, id)
		case 2:
			impact.ActiveRunIDs = append(impact.ActiveRunIDs, id)
		}
	}
	return impact, rows.Err()
}

func (s *Store) DeleteProfile(ctx context.Context, owner, id string, base int64) error {
	return s.withImmediateTx(ctx, func(q queryer) error {
		p, err := deletableProfile(ctx, q, owner, id)
		if err != nil {
			return err
		}
		if p.Revision != base {
			return fmt.Errorf("profile revision changed: %w", apperr.ErrConflict)
		}
		impact, err := readProfileDeletionImpact(ctx, q, owner, p)
		if err != nil {
			return err
		}
		if len(impact.Workers)+len(impact.EventRuleIDs)+len(impact.ScheduleIDs)+len(impact.ActiveRunIDs) != 0 {
			return fmt.Errorf("profile has Worker assignments, enabled automation or active Runs: %w", apperr.ErrConflict)
		}
		// Keep revisions addressable and reserve the ID permanently; neither
		// historical Runs nor disabled automation should bind to a new profile.
		_, err = q.ExecContext(ctx, `INSERT INTO custom_agent_profile_deletions(owner_user_id,definition_id) VALUES(?,?)`, owner, id)
		if err != nil {
			return mapStorageError("delete profile", err)
		}
		return nil
	})
}
