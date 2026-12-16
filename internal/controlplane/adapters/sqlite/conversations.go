package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"
	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
)

// New work follows the latest owner-scoped revision; receipts and bound history
// deliberately do not use this join.
const assignedDefinitionFrom = ` FROM containers w
	JOIN custom_agent_assignments a ON a.worker_id=w.id
	JOIN agent_run_definitions d ON d.owner_user_id=w.owner_user_id AND d.definition_id=a.definition_id
	WHERE w.custom_enabled=1 AND d.revision=(SELECT MAX(revision) FROM agent_run_definitions
		WHERE owner_user_id=w.owner_user_id AND definition_id=a.definition_id)`

const definitionRequiresPolicyOverrides = `(d.runtime_version='` + customruntime.Version + `' AND (
	EXISTS (SELECT 1 FROM json_each(d.tool_policies) p WHERE NOT EXISTS (
		SELECT 1 FROM json_each(:defaultToolPolicies) def WHERE def.key=p.key AND def.value=p.value))
	OR EXISTS (SELECT 1 FROM json_each(d.mcp_tools) m WHERE NOT EXISTS (
		SELECT 1 FROM json_each(:defaultMCPTools) def
		WHERE json_extract(def.value,'$.sourceId')=json_extract(m.value,'$.sourceId')
		  AND json_extract(def.value,'$.toolName')=json_extract(m.value,'$.toolName')
		  AND json_extract(def.value,'$.policy')=json_extract(m.value,'$.policy')))))`

var defaultToolPoliciesJSON, defaultMCPToolsJSON = func() (string, string) {
	defaults := customruntime.Inventory()
	tools, _ := json.Marshal(defaults.ToolPolicies)
	mcp, _ := json.Marshal(defaults.MCPTools)
	return string(tools), string(mcp)
}()

func policyOverrideArgs(args ...any) []any {
	return append(args, sql.Named("defaultToolPolicies", defaultToolPoliciesJSON), sql.Named("defaultMCPTools", defaultMCPToolsJSON))
}

const supportedPolicyOverrides = `(:policyOverrides OR NOT ` + definitionRequiresPolicyOverrides + `)`

const observedRuntimeDefinition = `(d.thinking_level='' OR :thinking)
	AND (d.runtime_version='' OR d.runtime_version=:runtime
		OR (d.runtime_version='` + customruntime.LegacyVersion + `' AND :runtime='` + customruntime.Version + `'))
	AND (d.runtime_version<>'` + customruntime.Version + `' OR (
		(NOT EXISTS (SELECT 1 FROM json_each(d.tools) WHERE value='save_report' AND json_extract(d.tool_policies,'$.save_report')<>'deny') OR :report)
		AND (NOT EXISTS (SELECT 1 FROM json_each(d.skills)) OR :commands OR :commandsV2)
		AND (:skillDirs OR NOT EXISTS (SELECT 1 FROM json_each(d.skills) WHERE key NOT IN ('daily-report','handoff-summary')))
		AND (NOT EXISTS (SELECT 1 FROM json_each(d.mcp_tools) WHERE json_extract(value,'$.policy')<>'deny') OR :commandsV2)))
	AND (:skill='' OR d.runtime_version<>'` + customruntime.Version + `' OR NOT :checkSelection
		OR EXISTS (SELECT 1 FROM json_each(d.skills) WHERE key=:skill))
	AND (:customTool='' OR (:customTool='save_report' AND d.runtime_version<>'` + customruntime.Version + `') OR (d.runtime_version='` + customruntime.Version + `'
		AND (NOT :checkSelection OR EXISTS (SELECT 1 FROM json_each(d.native_tools) WHERE value=:customTool)
			OR (EXISTS (SELECT 1 FROM json_each(d.tools) WHERE value=:customTool)
				AND EXISTS (SELECT 1 FROM json_each(d.tool_policies) WHERE key=:customTool AND value IN ('allow','ask'))))))
	AND (:mcpTool='' OR d.runtime_version<>'` + customruntime.Version + `' OR (:commandsV2 AND (NOT :checkSelection OR EXISTS (
		SELECT 1 FROM json_each(d.mcp_tools) m
		WHERE json_extract(m.value,'$.sourceId')=:mcpSource AND json_extract(m.value,'$.toolName')=:mcpTool
			AND json_extract(m.value,'$.policy') IN ('allow','ask')))))`

const observedDefinition = observedRuntimeDefinition + ` AND ` + supportedPolicyOverrides

func observedDefinitionArgs(scope agentrun.Scope, checkSelection bool, args ...any) []any {
	c := scope.RunCapabilities
	return policyOverrideArgs(append(args, sql.Named("thinking", c.ThinkingLevel), sql.Named("runtime", c.CustomRuntimeVersion),
		sql.Named("report", c.Report), sql.Named("commands", c.Commands), sql.Named("commandsV2", c.CommandsV2), sql.Named("skillDirs", c.SkillDirs),
		sql.Named("customTool", scope.RequiredCustomTool),
		sql.Named("skill", scope.RequiredSkill),
		sql.Named("mcpSource", scope.RequiredMCPSource), sql.Named("mcpTool", scope.RequiredMCPTool), sql.Named("checkSelection", checkSelection),
		sql.Named("policyOverrides", c.PolicyOverrides))...)
}

func (s *Store) AcceptConversationRun(ctx context.Context, scope agentrun.Scope, cid string, input agentrun.ConversationInput, enabled bool) (agentrun.Receipt, bool, error) {
	if cid == "" && !enabled {
		r, err := replayConversationRun(ctx, s.db, scope, cid, input, "manual")
		if errors.Is(err, apperr.ErrNotFound) {
			err = agentrun.ErrUnavailable
		}
		return r, false, err
	}
	return s.acceptConversationRun(ctx, scope, cid, input, "manual", enabled)
}

func (s *Store) acceptConversationRun(ctx context.Context, scope agentrun.Scope, cid string, input agentrun.ConversationInput, source string, enabled bool) (agentrun.Receipt, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return agentrun.Receipt{}, false, fmt.Errorf("begin conversation acceptance: %w", err)
	}
	defer tx.Rollback()
	r, fresh, err := acceptConversationRunTx(ctx, tx, scope, cid, input, source, enabled)
	if err != nil || !fresh {
		return r, fresh, err
	}
	if err := tx.Commit(); err != nil {
		return agentrun.Receipt{}, false, fmt.Errorf("commit conversation Run: %w", err)
	}
	return r, true, nil
}

func acceptConversationRunTx(ctx context.Context, tx *sql.Tx, scope agentrun.Scope, cid string, input agentrun.ConversationInput, source string, enabled bool) (agentrun.Receipt, bool, error) {
	var err error
	r := agentrun.Receipt{ConversationID: cid, RunID: uuid.NewString()}
	if cid == "" {
		if input.Input == "/compact" {
			replay, err := replayConversationRun(ctx, tx, scope, cid, input, source)
			if errors.Is(err, apperr.ErrNotFound) {
				err = fmt.Errorf("compaction requires a previous turn: %w", apperr.ErrInvalid)
			}
			return replay, false, err
		}
		r.ConversationID = uuid.NewString()
		const eligible = assignedDefinitionFrom + ` AND w.id=? AND w.owner_user_id=? AND d.definition_id=?
			AND w.status NOT IN ('released','deleting')
			AND (? <> 'manual' OR (` + observedRuntimeDefinition + `)) AND ` + supportedPolicyOverrides
		match := []any{scope.WorkerID, scope.Owner, input.DefinitionID, source}
		var created string
		err = tx.QueryRowContext(ctx, `INSERT INTO agent_conversations (id,owner_user_id,worker_id,definition_id,workspace_id,discovery_revision)
		SELECT ?,?,?,?,?,(SELECT COALESCE(MAX(discovery_revision),0)+1 FROM agent_conversations)
		WHERE NOT EXISTS (SELECT 1 FROM agent_runs WHERE source=? AND owner_user_id=? AND request_key=? AND (?='api' OR worker_id=?))
		AND EXISTS (SELECT 1`+eligible+`)
		RETURNING id`, observedDefinitionArgs(scope, true, append([]any{r.ConversationID, scope.Owner, scope.WorkerID, input.DefinitionID, input.WorkspaceID,
			source, scope.Owner, input.MessageID, source, scope.WorkerID}, match...)...)...).Scan(&created)
		if errors.Is(err, sql.ErrNoRows) {
			replay, err := replayConversationRun(ctx, tx, scope, cid, input, source)
			if errors.Is(err, apperr.ErrNotFound) {
				err = classifyAdmissionDenial(ctx, tx, scope, eligible, match, err)
			}
			return replay, false, err
		}
		if err == nil {
			mode := wire.Unattended
			if source == "manual" {
				mode = wire.Interactive
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO agent_runs (id,conversation_id,owner_user_id,request_key,worker_id,definition_id,input,source,pod_uid,mode)
			VALUES (?,?,?,?,?,?,?,?,?,?)`, r.RunID, r.ConversationID, scope.Owner, input.MessageID, scope.WorkerID, input.DefinitionID, input.Input, source, scope.PodUID, mode)
		}
	} else {
		// Preserve every receipt. Bypass only attempts with durable evidence
		// that the runner could not have changed the conversation's SDK history.
		const eligible = ` FROM agent_conversations c LEFT JOIN agent_runs r ON r.rowid=(
		  SELECT rowid FROM agent_runs WHERE conversation_id=c.id
		  AND NOT (
		    (status='failed' AND ((revision IS NULL AND dispatch_at IS NULL) OR failure IN (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)))
		    OR (status='cancelled' AND ((revision IS NULL AND dispatch_at IS NULL AND failure='release') OR failure IN (?,?)))
		  )
		  ORDER BY rowid DESC LIMIT 1
		)
		WHERE c.id=? AND c.owner_user_id=? AND c.worker_id=? AND ?
		AND (r.id IS NULL OR (r.status IN ('succeeded','cancelled','failed') AND r.revision IS NOT NULL))
		AND (? <> '/compact' OR r.id IS NOT NULL)
		AND NOT EXISTS (SELECT 1 FROM agent_runs WHERE conversation_id=c.id AND source='continuation' AND request_key=?)
		AND EXISTS (SELECT 1` + assignedDefinitionFrom + ` AND w.id=c.worker_id AND w.owner_user_id=c.owner_user_id AND d.definition_id=c.definition_id
			AND w.status NOT IN ('released','deleting') AND ` + observedDefinition + `)`
		match := []any{
			agentrun.FailureStartUnclaimed, agentrun.FailureSaveReportUnavailable, agentrun.FailureRunCommandsUnavailable, agentrun.FailureCustomRuntimeUnavailable,
			agentrun.FailureThinkingLevelUnavailable, wire.ThinkingLevelUnsupported,
			agentrun.FailurePolicyOverridesUnavailable, agentrun.FailureSkillDirsUnavailable, wire.ReportApprovalRequiredBeforePrompt,
			wire.RunCommandInvalid, wire.RunCommandNotSelected, wire.UnsupportedTransport, wire.MCPSourceUnavailable, wire.MCPSourceInvalid,
			wire.MCPToolNotSelected, wire.MCPPolicyDenied, wire.MCPApprovalDenied, wire.MCPConnectionFailed,
			wire.MCPToolUnavailable, wire.MCPCallFailed, wire.MCPEventUnavailable,
			agentrun.FailureReleaseUnclaimed, wire.CancelledBeforePrompt,
			cid, scope.Owner, scope.WorkerID, enabled, input.Input, input.MessageID}
		var created string
		err = tx.QueryRowContext(ctx, `INSERT INTO agent_runs (id,conversation_id,owner_user_id,request_key,worker_id,definition_id,input,source,previous_run_id,pod_uid,mode)
		SELECT ?,c.id,c.owner_user_id,?,c.worker_id,c.definition_id,?,'continuation',COALESCE(r.id,''),?,'interactive'`+eligible+
			` RETURNING id`, observedDefinitionArgs(scope, true, append([]any{r.RunID, input.MessageID, input.Input, scope.PodUID}, match...)...)...).Scan(&created)
		if errors.Is(err, sql.ErrNoRows) {
			replay, err := replayConversationRun(ctx, tx, scope, cid, input, "continuation")
			if !errors.Is(err, apperr.ErrNotFound) {
				return replay, false, err
			}
			if _, err := conversation(ctx, tx, scope, cid); err != nil {
				return agentrun.Receipt{}, false, err
			}
			if !enabled {
				return agentrun.Receipt{}, false, agentrun.ErrUnavailable
			}
			conflict := fmt.Errorf("conversation is not eligible for a new turn: %w", apperr.ErrConflict)
			return agentrun.Receipt{}, false, classifyAdmissionDenial(ctx, tx, scope, eligible, match, conflict)
		}
	}
	if err != nil {
		return agentrun.Receipt{}, false, fmt.Errorf("accept conversation Run: %w", err)
	}
	itemID := r.RunID
	if source != "api" {
		itemID = input.MessageID
	}
	if err := appendConversationEvents(ctx, tx, r.ConversationID,
		wire.Event{RunID: r.RunID, Type: "user", ID: itemID, Text: &input.Input},
		runEvent(r.RunID, agentrun.Accepted, 0)); err != nil {
		return agentrun.Receipt{}, false, err
	}
	return r, true, nil
}

func classifyAdmissionDenial(ctx context.Context, tx *sql.Tx, scope agentrun.Scope, eligible string, args []any, rejection error) error {
	if !scope.RunCapabilities.PolicyOverrides {
		probe := scope
		probe.RunCapabilities.PolicyOverrides = true
		var found bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1`+eligible+`)`, observedDefinitionArgs(probe, true, args...)...).Scan(&found); err != nil {
			return fmt.Errorf("classify tool policy capability: %w", err)
		}
		if found {
			return agentrun.ErrPolicyOverridesUnavailable
		}
	}
	return classifyCommandDenial(ctx, tx, scope, eligible, args, rejection)
}

// Classify a rejected command only if the same scoped turn would have been
// eligible without requiring the requested tool to be selected.
func classifyCommandDenial(ctx context.Context, tx *sql.Tx, scope agentrun.Scope, eligible string, args []any, rejection error) error {
	if scope.RequiredCustomTool == "" && scope.RequiredMCPTool == "" && scope.RequiredSkill == "" {
		return rejection
	}
	var found bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1`+eligible+`)`, observedDefinitionArgs(scope, false, args...)...).Scan(&found); err != nil {
		return fmt.Errorf("classify command selection: %w", err)
	}
	if found {
		return agentrun.ErrRunCommandNotSelected
	}
	return rejection
}

type conversationReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func replayConversationRun(ctx context.Context, db conversationReader, scope agentrun.Scope, cid string, input agentrun.ConversationInput, source string) (agentrun.Receipt, error) {
	var r agentrun.Receipt
	var worker, definition, workspace, text string
	err := db.QueryRowContext(ctx, `SELECT r.conversation_id,r.id,r.worker_id,r.definition_id,c.workspace_id,r.input
	FROM agent_runs r JOIN agent_conversations c ON c.id=r.conversation_id
	WHERE r.source=? AND r.owner_user_id=? AND r.request_key=? AND (?='api' OR r.worker_id=?)
	AND (?='' OR r.conversation_id=?)`, source, scope.Owner, input.MessageID, source, scope.WorkerID, cid, cid).
		Scan(&r.ConversationID, &r.RunID, &worker, &definition, &workspace, &text)
	if errors.Is(err, sql.ErrNoRows) {
		return agentrun.Receipt{}, apperr.ErrNotFound
	}
	if err != nil {
		return agentrun.Receipt{}, fmt.Errorf("find accepted conversation Run: %w", err)
	}
	if worker != scope.WorkerID || text != input.Input || (cid == "" && (definition != input.DefinitionID || workspace != input.WorkspaceID)) {
		return agentrun.Receipt{}, fmt.Errorf("message identity already used with different input: %w", apperr.ErrConflict)
	}
	return r, nil
}

func runEvent(id, status string, revision int64) wire.Event {
	return wire.Event{RunID: id, Type: "run", ID: id, Status: status, Revision: revision}
}

func appendConversationEvents(ctx context.Context, tx *sql.Tx, cid string, events ...wire.Event) error {
	if len(events) == 0 {
		return nil
	}
	seq, err := eventHighWater(ctx, tx, cid)
	if err != nil {
		return err
	}
	for _, e := range events {
		seq++
		e.Seq = seq
		data, err := json.Marshal(e)
		if err != nil {
			return fmt.Errorf("encode conversation event: %w", err)
		}
		if len(data) > wire.MaxEventBytes {
			return fmt.Errorf("conversation event exceeds encoded byte limit: %w", apperr.ErrInvalid)
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO agent_conversation_events (conversation_id,seq,event) VALUES (?,?,?)`, cid, seq, string(data)); err != nil {
			return fmt.Errorf("append conversation event: %w", err)
		}
	}
	return nil
}

func eventHighWater(ctx context.Context, tx *sql.Tx, cid string) (int64, error) {
	var n int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM agent_conversation_events WHERE conversation_id=?`, cid).Scan(&n); err != nil {
		return 0, fmt.Errorf("load conversation event high-water: %w", err)
	}
	return n, nil
}

func conversation(ctx context.Context, db conversationReader, scope agentrun.Scope, cid string) (agentrun.Conversation, error) {
	var c agentrun.Conversation
	err := db.QueryRowContext(ctx, `SELECT id,definition_id,workspace_id FROM agent_conversations
	WHERE id=? AND owner_user_id=? AND worker_id=?`, cid, scope.Owner, scope.WorkerID).
		Scan(&c.ConversationID, &c.DefinitionID, &c.WorkspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return c, apperr.ErrNotFound
	}
	if err != nil {
		return c, fmt.Errorf("read scoped Agent Run conversation: %w", err)
	}
	return c, nil
}

func (s *Store) RunDefinitions(ctx context.Context, scope agentrun.Scope) ([]agentrun.DefinitionSummary, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT d.definition_id,d.model,d.thinking_level,d.runtime_version,d.native_tools,d.tools,d.tool_policies,
	(SELECT json_group_array(key) FROM json_each(d.skills) WHERE key IS NOT NULL),d.mcp_tools`+assignedDefinitionFrom+`
	AND w.id=? AND w.owner_user_id=? AND w.status NOT IN ('released','deleting') AND `+observedDefinition+` ORDER BY d.definition_id`,
		observedDefinitionArgs(scope, true, scope.WorkerID, scope.Owner)...)
	if err != nil {
		return nil, fmt.Errorf("list Run definitions: %w", err)
	}
	defer rows.Close()
	var legacyMCP map[int][]wire.MCPToolRef
	out := []agentrun.DefinitionSummary{}
	for rows.Next() {
		var d agentrun.DefinitionSummary
		var native, tools, policies, skills, mcpTools []byte
		if err := rows.Scan(&d.DefinitionID, &d.Model, &d.ThinkingLevel, &d.RuntimeVersion, &native, &tools, &policies, &skills, &mcpTools); err != nil {
			return nil, fmt.Errorf("read Run definition: %w", err)
		}
		if d.RuntimeVersion == customruntime.LegacyVersion {
			d.NeedsReport, d.NeedsSkills = true, true
			d.Commands = []agentrun.Command{
				{Name: "compact", Kind: "command", Description: "Compact the conversation history."},
				{Name: "skill:" + customruntime.SkillName, Kind: "skill", Description: "Apply the daily report skill.", ArgumentHint: "[input]"},
			}
			if customruntime.ReportPolicy != "deny" {
				d.Commands = append(d.Commands, agentrun.Command{Name: "tool:" + wire.ReportTool, Kind: "command", Description: "Write and save a Markdown report.", ArgumentHint: "<instructions>"})
			}
			if scope.RunCapabilities.CustomMCPConfigured && customruntime.MCPPolicy != "deny" {
				d.Commands = append(d.Commands, agentrun.Command{Name: "mcp:" + customruntime.MCPSourceID + ":" + customruntime.MCPToolName, Kind: "command", Description: "Invoke the managed lookup tool.", ArgumentHint: "[JSON object]"})
			}
			out = append(out, d)
			continue
		}
		var toolNames, skillNames []string
		if err := json.Unmarshal(tools, &toolNames); err != nil {
			return nil, fmt.Errorf("read definition tools: %w", err)
		}
		if err := json.Unmarshal(skills, &skillNames); err != nil {
			return nil, fmt.Errorf("read definition skill names: %w", err)
		}
		var toolPolicies map[string]string
		if err := json.Unmarshal(policies, &toolPolicies); err != nil {
			return nil, fmt.Errorf("read definition tool policies: %w", err)
		}
		var refs []wire.MCPToolRef
		if err := json.Unmarshal(mcpTools, &refs); err != nil {
			return nil, fmt.Errorf("read definition MCP tools: %w", err)
		}
		d.NeedsReport, d.NeedsSkills, d.NeedsMCP = slices.Contains(toolNames, wire.ReportTool), len(skillNames) != 0, len(refs) != 0
		if d.RuntimeVersion == customruntime.Version {
			d.NeedsReport = d.NeedsReport && toolPolicies[wire.ReportTool] != "deny"
			d.NeedsMCP = slices.ContainsFunc(refs, func(ref wire.MCPToolRef) bool { return ref.Policy != "deny" })
		}
		d.Commands = []agentrun.Command{{Name: "compact", Kind: "command", Description: "Compact the conversation history."}}
		var names []string
		if err := json.Unmarshal(native, &names); err != nil {
			return nil, fmt.Errorf("read definition native tools: %w", err)
		}
		for _, name := range names {
			d.Commands = append(d.Commands, agentrun.Command{Name: "tool:" + name, Kind: "command",
				Description: "Invoke the " + name + " native tool.", ArgumentHint: "<JSON object>"})
		}
		for _, name := range toolNames {
			if toolPolicies[name] == "deny" {
				continue
			}
			description, hint := "Invoke the "+name+" tool.", "[JSON object]"
			if name == wire.ReportTool {
				description, hint = "Write and save a Markdown report.", "<instructions>"
			}
			d.Commands = append(d.Commands, agentrun.Command{
				Name: "tool:" + name, Kind: "command",
				Description: description, ArgumentHint: hint,
			})
		}
		sort.Strings(skillNames)
		for _, name := range skillNames {
			d.Commands = append(d.Commands, agentrun.Command{
				Name: "skill:" + name, Kind: "skill",
				Description: "Apply the " + name + " skill.", ArgumentHint: "[input]",
			})
		}
		if d.RuntimeVersion == customruntime.Version {
			d.ManagedMCP = refs
			for _, ref := range refs {
				if ref.Policy != "deny" {
					d.Commands = append(d.Commands, agentrun.Command{Name: "mcp:" + ref.SourceID + ":" + ref.ToolName, Kind: "command",
						Description: "Invoke the " + ref.ToolName + " MCP tool.", ArgumentHint: "[JSON object]"})
				}
			}
			out = append(out, d)
			continue
		}
		if d.NeedsMCP && scope.RunCapabilities.CommandsV2 {
			if legacyMCP == nil {
				legacyMCP = make(map[int][]wire.MCPToolRef)
			}
			legacyMCP[len(out)] = refs
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil || len(legacyMCP) == 0 {
		return out, err
	}
	// Only legacy MCP definitions depend on native assembly. Managed discovery
	// uses the authenticated runtime catalog even on a Worker with no native MCP.
	state, err := s.GetMCPState(ctx, scope.WorkerID)
	if err != nil {
		return nil, err
	}
	if state.Revision > 0 && state.Digest != "" {
		httpSources := make(map[string]bool)
		for _, source := range state.Snapshot.Agents["omp"] {
			if source.Enabled && source.Transport == "http" {
				httpSources[source.ID] = true
			}
		}
		for i, refs := range legacyMCP {
			for _, ref := range refs {
				if ref.Policy != "deny" && httpSources[ref.SourceID] {
					out[i].Commands = append(out[i].Commands, agentrun.Command{
						Name: "mcp:" + ref.SourceID + ":" + ref.ToolName, Kind: "command",
						Description: "Invoke the " + ref.ToolName + " MCP tool.", ArgumentHint: "[JSON object]",
					})
				}
			}
		}
	}
	return out, nil
}

func (s *Store) RunConversations(ctx context.Context, scope agentrun.Scope) ([]agentrun.Conversation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,definition_id,workspace_id FROM agent_conversations WHERE owner_user_id=? AND worker_id=? ORDER BY discovery_revision`, scope.Owner, scope.WorkerID)
	if err != nil {
		return nil, fmt.Errorf("list Agent Run conversations: %w", err)
	}
	defer rows.Close()
	out := []agentrun.Conversation{}
	for rows.Next() {
		var c agentrun.Conversation
		if err := rows.Scan(&c.ConversationID, &c.DefinitionID, &c.WorkspaceID); err != nil {
			return nil, fmt.Errorf("read Agent Run conversation: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) ConversationRevisions(ctx context.Context) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT c.worker_id,MAX(c.discovery_revision) FROM agent_conversations c
	JOIN containers w ON w.id=c.worker_id AND w.owner_user_id=c.owner_user_id GROUP BY c.worker_id`)
	if err != nil {
		return nil, fmt.Errorf("read conversation discovery revisions: %w", err)
	}
	defer rows.Close()
	out := make(map[string]int64)
	for rows.Next() {
		var id string
		var revision int64
		if err := rows.Scan(&id, &revision); err != nil {
			return nil, fmt.Errorf("read Worker discovery revision: %w", err)
		}
		out[id] = revision
	}
	return out, rows.Err()
}

func (s *Store) ConversationSnapshot(ctx context.Context, scope agentrun.Scope, cid string) (agentrun.Snapshot, error) {
	var snap agentrun.Snapshot
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return snap, fmt.Errorf("begin conversation snapshot: %w", err)
	}
	defer tx.Rollback()
	c, err := conversation(ctx, tx, scope, cid)
	if err != nil {
		return snap, err
	}
	snap.ConversationID, snap.DefinitionID = c.ConversationID, c.DefinitionID
	var r agentrun.RunSummary
	err = tx.QueryRowContext(ctx, `SELECT id,status,COALESCE(revision,0) FROM agent_runs WHERE conversation_id=? ORDER BY rowid DESC LIMIT 1`, cid).
		Scan(&r.RunID, &r.Status, &r.Revision)
	if err != nil {
		return snap, fmt.Errorf("read latest conversation Run: %w", err)
	}
	snap.Runs = []agentrun.RunSummary{r}
	if agentrun.Active(r.Status) {
		snap.ActiveRunID = r.RunID
	}
	snap.SnapshotCursor, err = eventHighWater(ctx, tx, cid)
	if err != nil {
		return snap, err
	}
	snap.EventPage, err = conversationPage(ctx, tx, cid, 0, snap.SnapshotCursor, scope.EventDelta)
	return snap, err
}

func (s *Store) ConversationEvents(ctx context.Context, scope agentrun.Scope, cid string, after int64, through *int64) (agentrun.EventPage, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return agentrun.EventPage{}, fmt.Errorf("begin conversation replay: %w", err)
	}
	defer tx.Rollback()
	if guard := scope.AuthGuard; guard != nil {
		var enabled bool
		err := tx.QueryRowContext(ctx, `SELECT enabled FROM accounts WHERE id=?`, scope.Owner).Scan(&enabled)
		if errors.Is(err, sql.ErrNoRows) || err == nil && !enabled {
			return agentrun.EventPage{}, agentrun.ErrHistoryAccountRevoked
		}
		if err != nil {
			return agentrun.EventPage{}, fmt.Errorf("recheck conversation account: %w", err)
		}
		var status, owner, refsJSON string
		var paseoRev uint64
		var desiredRev int64
		err = tx.QueryRowContext(ctx, `SELECT status,owner_user_id,paseo_revision,desired_revision,COALESCE(k8s_refs_json,'') FROM containers WHERE id=?`, scope.WorkerID).
			Scan(&status, &owner, &paseoRev, &desiredRev, &refsJSON)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (status != "running" || owner != scope.Owner || paseoRev != guard.PaseoRevision || desiredRev != guard.DesiredRevision || refsJSON != guard.K8sRefsJSON) {
			return agentrun.EventPage{}, agentrun.ErrHistoryTargetChanged
		}
		if err != nil {
			return agentrun.EventPage{}, fmt.Errorf("recheck conversation Worker: %w", err)
		}
	}
	if _, err := conversation(ctx, tx, scope, cid); err != nil {
		return agentrun.EventPage{}, err
	}
	high, err := eventHighWater(ctx, tx, cid)
	if err != nil {
		return agentrun.EventPage{}, err
	}
	end := high
	if through != nil {
		end = *through
	}
	if after < 0 || end < after || end > high {
		return agentrun.EventPage{}, apperr.ErrConflict
	}
	return conversationPage(ctx, tx, cid, after, end, scope.EventDelta)
}

func conversationPage(ctx context.Context, tx *sql.Tx, cid string, after, through int64, eventDelta bool) (agentrun.EventPage, error) {
	p := agentrun.EventPage{Cursor: after, Events: []json.RawMessage{}}
	rows, err := tx.QueryContext(ctx, `SELECT seq,event FROM agent_conversation_events
	WHERE conversation_id=? AND seq>? AND seq<=? ORDER BY seq LIMIT ?`, cid, after, through, wire.EventPageCount)
	if err != nil {
		return p, fmt.Errorf("query conversation page: %w", err)
	}
	if eventDelta {
		defer rows.Close()
		var size int
		for rows.Next() {
			var seq int64
			var content []byte
			if err := rows.Scan(&seq, &content); err != nil {
				return p, fmt.Errorf("read conversation page: %w", err)
			}
			if seq != p.Cursor+1 {
				return p, apperr.ErrConflict
			}
			if len(p.Events) > 0 && size+len(content)+1 > wire.EventPageBytes {
				return p, nil
			}
			size += len(content) + 1
			p.Cursor = seq
			p.Events = append(p.Events, content)
		}
		if err := rows.Err(); err != nil {
			return p, err
		}
		if len(p.Events) < wire.EventPageCount && p.Cursor < through {
			return p, apperr.ErrConflict
		}
		return p, nil
	}
	type rawRow struct {
		seq     int64
		content []byte
	}
	rawRows := make([]rawRow, 0, wire.EventPageCount)
	var rawSize int
	truncatedByRawBytes := false
	for rows.Next() {
		var seq int64
		var content []byte
		if err := rows.Scan(&seq, &content); err != nil {
			rows.Close()
			return p, fmt.Errorf("read conversation page: %w", err)
		}
		rawRows = append(rawRows, rawRow{seq: seq, content: content})
		rawSize += len(content) + 1
		if len(rawRows) > 1 && rawSize > wire.EventPageBytes+wire.EventPageCount*16 {
			truncatedByRawBytes = true
			break
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return p, err
	}
	if err := rows.Close(); err != nil {
		return p, fmt.Errorf("close conversation page: %w", err)
	}
	assistantText := make(map[[2]string]string)
	var size int
	for _, r := range rawRows {
		if r.seq != p.Cursor+1 {
			return p, apperr.ErrConflict
		}
		out := r.content
		if bytes.Contains(r.content, []byte(`"assistant"`)) {
			var ev wire.Event
			if err := json.Unmarshal(r.content, &ev); err != nil {
				return p, fmt.Errorf("decode conversation event: %w", err)
			}
			if ev.Type == "assistant" {
				key := [2]string{ev.RunID, ev.ID}
				if ev.Text != nil {
					assistantText[key] = *ev.Text
				} else if ev.TextDelta != nil {
					base, ok := assistantText[key]
					if !ok && after > 0 {
						base, err = reconstructAssistantText(ctx, tx, cid, after, ev.RunID, ev.ID)
						if err != nil {
							return p, err
						}
					}
					full := base + *ev.TextDelta
					assistantText[key] = full
					ev.Text = &full
					ev.TextDelta = nil
					out, err = json.Marshal(ev)
					if err != nil {
						return p, fmt.Errorf("materialize assistant event: %w", err)
					}
				}
			}
		}
		if len(p.Events) > 0 && size+len(out)+1 > wire.EventPageBytes {
			return p, nil
		}
		size += len(out) + 1
		p.Cursor = r.seq
		p.Events = append(p.Events, out)
	}
	if !truncatedByRawBytes && len(p.Events) < wire.EventPageCount && p.Cursor < through {
		return p, apperr.ErrConflict
	}
	return p, nil
}

func reconstructAssistantText(ctx context.Context, tx *sql.Tx, cid string, uptoSeq int64, runID, itemID string) (string, error) {
	// Walk backward on the (conversation_id, seq) primary key and stop at the
	// most recent full-text event for (runID, itemID) instead of scanning from seq 1.
	rows, err := tx.QueryContext(ctx, `SELECT event FROM agent_conversation_events
	WHERE conversation_id=? AND seq<=?
	ORDER BY seq DESC`, cid, uptoSeq)
	if err != nil {
		return "", fmt.Errorf("reconstruct assistant text: %w", err)
	}
	defer rows.Close()
	var deltas []string
	var base string
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return "", fmt.Errorf("scan assistant text: %w", err)
		}
		if !bytes.Contains(raw, []byte(`"assistant"`)) {
			continue
		}
		var ev wire.Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			return "", fmt.Errorf("decode assistant event: %w", err)
		}
		if ev.Type != "assistant" || ev.RunID != runID || ev.ID != itemID {
			continue
		}
		if ev.Text != nil {
			base = *ev.Text
			break
		}
		if ev.TextDelta != nil {
			deltas = append(deltas, *ev.TextDelta)
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(deltas) == 0 {
		return base, nil
	}
	var b strings.Builder
	b.WriteString(base)
	for i := len(deltas) - 1; i >= 0; i-- {
		b.WriteString(deltas[i])
	}
	return b.String(), nil
}

func (s *Store) ConversationControl(ctx context.Context, scope agentrun.Scope, rid string, c wire.Control) (agentrun.Job, bool, error) {
	var j agentrun.Job
	var fingerprint string
	err := s.db.QueryRowContext(ctx, agentRunSelect+`,r.pod_uid,r.cancel_confirmed,COALESCE(k.fingerprint,'')`+agentRunFrom+`
	LEFT JOIN agent_run_controls k ON k.run_id=r.id AND k.message_id=?
	WHERE r.id=? AND r.conversation_id=? AND r.owner_user_id=? AND r.worker_id=?`, c.MessageID, rid, c.ConversationID, scope.Owner, scope.WorkerID).
		Scan(&j.RunID, &j.ConversationID, &j.DefinitionID, &j.WorkerID, &j.Status, &j.Revision, &j.ContentID, &j.PodUID, &j.CancelConfirmed, &fingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return j, false, apperr.ErrNotFound
	}
	if err != nil {
		return j, false, fmt.Errorf("look up scoped Run control: %w", err)
	}
	j.Owner = scope.Owner
	if fingerprint != "" && fingerprint != agentrun.ControlFingerprint(c) {
		return j, false, apperr.ErrConflict
	}
	// Terminal Runs may still have a durable Worker receipt for a lost response.
	return j, fingerprint != "", nil
}

func (s *Store) RecordConversationControl(ctx context.Context, j agentrun.Job, c wire.Control) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin Run control receipt: %w", err)
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO agent_run_controls (run_id,message_id,fingerprint) VALUES (?,?,?)
	ON CONFLICT (run_id,message_id) DO UPDATE SET fingerprint=excluded.fingerprint
	WHERE agent_run_controls.fingerprint=excluded.fingerprint`, j.RunID, c.MessageID, agentrun.ControlFingerprint(c))
	if err != nil {
		return fmt.Errorf("save Run control receipt: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return apperr.ErrConflict
	}
	if c.Action == "cancel" {
		// The receipt proves cancellation was accepted, not that the SDK turn
		// is terminal or that no prompt was sent. Recover only an observation
		// timeout that predates this proof, and observe the original binding again.
		res, err := tx.ExecContext(ctx, `UPDATE agent_runs SET status='dispatching',failure=''
			WHERE id=? AND status='unknown' AND failure IN (?,?) AND cancel_confirmed=0`,
			j.RunID, agentrun.FailureClaimUnconfirmed, agentrun.FailureObservationUnavailable)
		if err != nil {
			return fmt.Errorf("recover Run observation after cancel receipt: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("check Run observation recovery: %w", err)
		}
		if n != 0 {
			if err := appendConversationEvents(ctx, tx, j.ConversationID, runEvent(j.RunID, agentrun.Dispatching, j.Revision)); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE agent_runs SET cancel_confirmed=1 WHERE id=? AND cancel_confirmed=0`, j.RunID); err != nil {
			return fmt.Errorf("record Run cancel confirmation: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit Run control receipt: %w", err)
	}
	return nil
}
