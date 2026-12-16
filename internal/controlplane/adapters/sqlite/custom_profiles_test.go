package sqlite

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
	"github.com/pressly/goose/v3"
)

func TestCustomProfileMigrationPreservesOMPVisibilityAndBoundRun(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "pre-492.db")
	before, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = before.Close() })
	goose.SetBaseFS(migrationsFS)
	if err := goose.SetDialect("sqlite"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(before, "migrations", 44); err != nil {
		t.Fatal(err)
	}
	_, err = before.Exec(`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES ('a','alice','',0,1,1),('b','bob','',0,1,1);
	INSERT INTO containers(id,name,framework,status,owner_user_id,k8s_refs_json) VALUES
	('both','combined','codex','released','a','{"combination":{"agents":{"omp":{}}}}'),('codex','native','codex','running','a',NULL),('omp','native','omp','running','b',NULL);
	INSERT INTO agent_run_definitions(owner_user_id,definition_id,revision,model,system_instructions,content_id) VALUES
	('a','ap-daily-report',1,'offline/old','original content','digest-one'),('a','ap-daily-report',2,'offline/new','new content','digest-two'),('b','private',1,'offline/bob','private','digest-bob');
	INSERT INTO agent_conversations(id,owner_user_id,worker_id,definition_id,discovery_revision) VALUES ('conversation','a','both','ap-daily-report',1);
	INSERT INTO agent_runs(id,conversation_id,owner_user_id,request_key,worker_id,definition_id,input,status,revision,report) VALUES
	('run','conversation','a','submitted','both','ap-daily-report','input','succeeded',1,'saved report');`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = before.Exec(`INSERT INTO agent_conversations(id,owner_user_id,worker_id,definition_id,discovery_revision)
	VALUES ('retiring-conversation','b','omp','private',2);
	INSERT INTO agent_runs(id,conversation_id,owner_user_id,request_key,worker_id,definition_id,input,status,revision,report)
	VALUES ('retiring-run','retiring-conversation','b','retiring-key','omp','private','input','running',1,'retained report');
	INSERT INTO agent_run_artifacts(run_id,artifact_id,name,size,sha256)
	VALUES ('retiring-run','report','report.md',16,'retained-digest');
	INSERT INTO agent_event_rules(id,owner_user_id,worker_id,definition_id,enabled,requires_report,source,event_type,input_template)
	VALUES ('event','b','omp','private',1,0,'fixture','record','{{payload}}');
	INSERT INTO agent_schedules(id,owner_user_id,worker_id,definition_id,enabled,requires_report,input,cron,timezone,next_due)
	VALUES ('schedule','b','omp','private',1,0,'input','0 9 * * *','UTC',unixepoch());`)
	if err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(before, "migrations", 45); err != nil {
		t.Fatal(err)
	}
	// Represent a schema-45 Worker disabled after its profile was assigned.
	if _, err := before.Exec(`INSERT INTO containers(id,name,framework,status,owner_user_id,custom_enabled) VALUES('paused','paused','omp','running','a',0);
		INSERT INTO custom_agent_assignments(worker_id,definition_id) VALUES('paused','ap-daily-report')`); err != nil {
		t.Fatal(err)
	}
	if err := before.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if enabled, err := s.RuntimeEnabled(ctx, "a", "paused"); err != nil || enabled {
		t.Fatalf("schema-45 disabled Worker changed on upgrade: enabled=%t, err=%v", enabled, err)
	}
	saved, err := s.ProfileAssignments(ctx, "a", "paused", "")
	if err != nil || len(saved) != 1 || saved[0].ProfileID != "ap-daily-report" {
		t.Fatalf("schema-45 dormant assignment lost on upgrade: %+v, err=%v", saved, err)
	}
	for _, tc := range []struct{ owner, worker, id string }{{"a", "both", "ap-daily-report"}, {"b", "omp", "private"}, {"a", "codex", ""}} {
		enabled, err := s.RuntimeEnabled(ctx, tc.owner, tc.worker)
		if err != nil || enabled != (tc.id != "") {
			t.Fatalf("migration worker %s enabled=%t, %v", tc.worker, enabled, err)
		}
		rows, err := s.ProfileAssignments(ctx, tc.owner, tc.worker, "")
		if err != nil || tc.id == "" && len(rows) != 0 || tc.id != "" && (len(rows) != 1 || rows[0].ProfileID != tc.id || rows[0].Source != "legacy") {
			t.Fatalf("migration assignments %s: %+v, %v", tc.worker, rows, err)
		}
	}
	legacy, err := s.GetProfile(ctx, "a", "ap-daily-report", 1)
	if err != nil || legacy.ThinkingLevel != "" || legacy.ContentID != "digest-one" {
		t.Fatalf("migration changed omitted thinking level or content binding: %+v, %v", legacy, err)
	}
	official, err := s.ListProfiles(ctx, "a", "official")
	if err != nil || len(official) != 0 {
		t.Fatalf("collision was relabeled as an official preset: %+v, %v", official, err)
	}
	if _, err := s.AdoptProfile(ctx, "a", "ap-daily-report", agentrun.DailyReportProfile().AvailableVersion, 2); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("overwrote legacy collision: %v", err)
	}
	run, err := s.GetAgentRun(ctx, "a", "run")
	if err != nil || run.ContentID != "digest-one" || run.Revision != 1 || run.Report != "saved report" || run.ObservedRuntimeVersion != "" {
		t.Fatalf("historical binding or report lost: %+v, %v", run, err)
	}
	if err := s.DeleteProfile(ctx, "a", "ap-daily-report", 2); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("deleted reserved legacy collision: %v", err)
	}
	if err := s.SetProfileAssignment(ctx, "b", "omp", "private", false); err != nil {
		t.Fatal(err)
	}
	impact, err := s.ProfileDeletionImpact(ctx, "b", "private")
	if err != nil || impact.Revision != 1 || len(impact.Workers) != 0 ||
		len(impact.EventRuleIDs) != 1 || impact.EventRuleIDs[0] != "event" ||
		len(impact.ScheduleIDs) != 1 || impact.ScheduleIDs[0] != "schedule" ||
		len(impact.ActiveRunIDs) != 1 || impact.ActiveRunIDs[0] != "retiring-run" {
		t.Fatalf("incorrect impact after unassignment: %+v, %v", impact, err)
	}
	for _, resolve := range []string{
		`UPDATE agent_runs SET status='succeeded' WHERE id='retiring-run'`,
		`UPDATE agent_event_rules SET enabled=0 WHERE id='event'`,
		`UPDATE agent_schedules SET enabled=0,next_due=NULL WHERE id='schedule'`,
	} {
		if err := s.DeleteProfile(ctx, "b", "private", 1); !errors.Is(err, apperr.ErrConflict) {
			t.Fatalf("deleted profile before resolving %s: %v", resolve, err)
		}
		if _, err := s.db.ExecContext(ctx, resolve); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteProfile(ctx, "b", "private", 1); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if _, err := reopened.GetProfile(ctx, "b", "private", 0); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("deletion did not persist: %v", err)
	}
	if _, err := reopened.PublishRunDefinition(ctx, "b", "private", agentrun.Definition{Model: "offline/raw", SystemInstructions: "recreate"}); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("legacy publisher recreated a deleted profile: %v", err)
	}
	retained, err := reopened.GetAgentRun(ctx, "b", "retiring-run")
	if err != nil || retained.Revision != 1 || retained.ContentID != "digest-bob" || retained.Report != "retained report" ||
		len(retained.Artifacts) != 1 || retained.Artifacts[0].SHA256 != "retained-digest" {
		t.Fatalf("deletion lost historical Run evidence: %+v, %v", retained, err)
	}

	if _, err := reopened.CreateProfile(ctx, "b", "race", "", agentrun.ProfileContent{Name: "race", Model: "offline/race", SystemInstructions: "race"}); err != nil {
		t.Fatal(err)
	}
	start, assigned := make(chan struct{}), make(chan error, 1)
	go func() {
		<-start
		assigned <- reopened.SetProfileAssignment(ctx, "b", "omp", "race", true)
	}()
	close(start)
	deleteErr := reopened.DeleteProfile(ctx, "b", "race", 1)
	assignErr := <-assigned
	if !(deleteErr == nil && errors.Is(assignErr, apperr.ErrNotFound)) &&
		!(assignErr == nil && errors.Is(deleteErr, apperr.ErrConflict)) {
		t.Fatalf("assignment and deletion were not serialized: assign=%v delete=%v", assignErr, deleteErr)
	}
}

func TestCustomProfileOfficialUpgradeIsExplicitAndAccountScoped(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	_, err := s.db.Exec(`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES('a','alice','',0,1,1),('b','bob','',0,1,1);
	INSERT INTO containers(id,name,framework,status,owner_user_id,custom_enabled) VALUES ('one','one','omp','running','a',1),('two','two','omp','running','b',1);
	INSERT INTO agent_run_definitions(owner_user_id,definition_id,revision,model,system_instructions,content_id,profile_name,runtime_version,official_version)
	VALUES('a','ap-daily-report',1,'offline/v0','old release','old-digest','以前的日报','previous-runtime','previous-release');`)
	if err != nil {
		t.Fatal(err)
	}
	latest := agentrun.DailyReportProfile()
	if err := s.SetProfileAssignment(ctx, "a", "one", latest.ID, true); err != nil {
		t.Fatal(err)
	}
	current, err := s.GetProfile(ctx, "a", latest.ID, 0)
	if err != nil || current.OfficialVersion != "previous-release" || current.AvailableVersion != latest.AvailableVersion || current.WorkerCount != 1 {
		t.Fatalf("assign implicitly changed adopted version: %+v, %v", current, err)
	}
	if _, err := s.AdoptProfile(ctx, "a", latest.ID, latest.AvailableVersion, 0); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("stale adoption succeeded: %v", err)
	}
	updated, err := s.AdoptProfile(ctx, "a", latest.ID, latest.AvailableVersion, 1)
	if err != nil || updated.Revision != 2 || updated.OfficialVersion != latest.AvailableVersion || updated.ContentID == current.ContentID {
		t.Fatalf("explicit adoption: %+v, %v", updated, err)
	}
	history, err := s.ProfileVersions(ctx, "a", latest.ID)
	if err != nil || len(history) != 2 || !reflect.DeepEqual(history[0], updated) || !reflect.DeepEqual(history[1], current) {
		t.Fatalf("upgrade changed immutable original: %+v, %v", history, err)
	}
	other, err := s.GetProfile(ctx, "b", latest.ID, 0)
	if err != nil || other.Revision != 0 || other.OfficialVersion != "" || other.WorkerCount != 0 {
		t.Fatalf("adoption leaked to another account: %+v, %v", other, err)
	}
	if err := s.SetProfileAssignment(ctx, "b", "two", latest.ID, true); err != nil {
		t.Fatal(err)
	}
	other, err = s.GetProfile(ctx, "b", latest.ID, 0)
	if err != nil || other.Revision != 1 || other.ContentID != updated.ContentID || other.OfficialVersion != latest.AvailableVersion {
		t.Fatalf("first add did not bind latest release in second account: %+v, %v", other, err)
	}
}

func TestCustomProfileV1CapabilityMigrationAndRollback(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "profiles.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	goose.SetBaseFS(migrationsFS)
	if err := goose.SetDialect("sqlite"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, "migrations", 46); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES('a','alice','',0,1,1);
		INSERT INTO agent_run_definitions(owner_user_id,definition_id,revision,model,system_instructions,content_id,profile_name,runtime_version,thinking_level)
		VALUES('a','legacy',1,'offline/old','original text','bound-content','Legacy','ap-custom/v1','high');`); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p, err := s.GetProfile(ctx, "a", "legacy", 1)
	if err != nil || p.ContentID != "bound-content" || p.ThinkingLevel != "high" || p.RuntimeVersion != customruntime.LegacyVersion ||
		p.ToolPolicies[wire.ReportTool] != "allow" || !reflect.DeepEqual(p.MCPTools, customruntime.LegacyInventory().MCPTools) {
		t.Fatalf("v1 effective revision changed: %+v, %v", p, err)
	}
	if err := goose.DownTo(db, "migrations", 48); err != nil {
		t.Fatal(err)
	}
	var runtime, content, thinking, text string
	if err := db.QueryRow(`SELECT runtime_version,content_id,thinking_level,system_instructions FROM agent_run_definitions WHERE definition_id='legacy'`).
		Scan(&runtime, &content, &thinking, &text); err != nil || runtime != customruntime.LegacyVersion || content != "bound-content" || thinking != "high" || text != "original text" {
		t.Fatalf("rollback changed v1 row: %q %q %q %q, %v", runtime, content, thinking, text, err)
	}
	if err := goose.UpTo(db, "migrations", 49); err != nil {
		t.Fatal(err)
	}
	draft := agentrun.ProfileContent{Name: "Edited", Model: p.Model, ThinkingLevel: p.ThinkingLevel, SystemInstructions: p.SystemInstructions}
	v1, err := s.PublishProfile(ctx, "a", p.ID, p.Revision, draft)
	if err != nil || v1.RuntimeVersion != customruntime.LegacyVersion || !reflect.DeepEqual(v1.MCPTools, p.MCPTools) {
		t.Fatalf("omitted edit changed legacy behavior: %+v, %v", v1, err)
	}
	draft.NativeTools = []string{"read"}
	v2, err := s.PublishProfile(ctx, "a", p.ID, v1.Revision, draft)
	if err != nil || v2.RuntimeVersion != customruntime.Version || len(v2.MCPTools) != 0 || v2.ToolPolicies[wire.ReportTool] != "allow" {
		t.Fatalf("explicit v2 edit did not preserve report or implicitly granted MCP: %+v, %v", v2, err)
	}
	if err := goose.DownTo(db, "migrations", 48); err == nil {
		t.Fatal("downgrade silently discarded published v2 capability state")
	}
}

func TestCustomProfileSelectionsShapeDirectoryAndBoundRevision(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	const owner, worker = "a", "ctr-000000000019"
	if _, err := s.db.Exec(`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES ('a','alice','',0,1,1);
		INSERT INTO containers(id,name,framework,status,owner_user_id,custom_enabled) VALUES ('ctr-000000000019','worker','omp','running','a',1)`); err != nil {
		t.Fatal(err)
	}
	inventory := customruntime.Inventory()
	mcp := inventory.MCPTools[0]
	for _, tc := range []struct {
		id   string
		caps agentrun.ProfileCapabilities
	}{
		{"a", agentrun.ProfileCapabilities{NativeTools: []string{"read"}, Skills: map[string]string{"daily-report": ""}}},
		{"b", agentrun.ProfileCapabilities{NativeTools: []string{"bash"}, Tools: []string{wire.ReportTool}, ToolPolicies: map[string]string{wire.ReportTool: "allow"}, MCPTools: []wire.MCPToolRef{mcp}}},
		{"c", agentrun.ProfileCapabilities{}},
		{"d", agentrun.ProfileCapabilities{NativeTools: []string{"write"}, Skills: map[string]string{"handoff-summary": ""}, MCPTools: inventory.MCPTools[1:2]}},
	} {
		input := agentrun.ProfileContent{Name: tc.id, Model: "offline/model", SystemInstructions: "Use the selected tools.", ProfileCapabilities: tc.caps}
		p, err := s.CreateProfile(ctx, owner, tc.id, "", input)
		if err != nil {
			t.Fatal(err)
		}
		saved, err := s.GetProfile(ctx, owner, tc.id, 1)
		if err != nil || saved.ContentID != p.ContentID || !reflect.DeepEqual(saved.ProfileCapabilities, p.ProfileCapabilities) {
			t.Fatalf("profile %s lost its revision selection: %+v, %v", tc.id, saved, err)
		}
		for name := range tc.caps.Skills {
			if saved.Skills[name] != customruntime.SkillDirMarker(name) {
				t.Fatalf("profile %s did not freeze skill %s: %q", tc.id, name, saved.Skills[name])
			}
		}
		assignTestProfile(t, s, owner, worker, tc.id)
	}
	scope := agentrun.Scope{Owner: owner, WorkerID: worker, RunCapabilities: agentrun.RunCapabilities{Report: true, CommandsV2: true, CustomRuntimeVersion: customruntime.Version, CustomMCPConfigured: true}}
	definitions, err := s.RunDefinitions(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, d := range definitions {
		for _, command := range d.Commands {
			got[d.DefinitionID] = append(got[d.DefinitionID], command.Name)
		}
	}
	second := inventory.MCPTools[1]
	want := map[string][]string{
		"a": {"compact", "tool:read", "skill:daily-report"},
		"b": {"compact", "tool:bash", "tool:save_report", "mcp:" + mcp.SourceID + ":" + mcp.ToolName},
		"c": {"compact"},
		"d": {"compact", "tool:write", "skill:handoff-summary", "mcp:" + second.SourceID + ":" + second.ToolName},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("command directories = %v, want %v", got, want)
	}
	receipt, fresh, err := s.AcceptConversationRun(ctx, scope, "", agentrun.ConversationInput{DefinitionID: "a", MessageID: "first", WorkspaceID: "repo", Input: "summarize"}, true)
	if err != nil || !fresh {
		t.Fatalf("accept A: %+v, %v", receipt, err)
	}
	version, bound, err := s.BindAgentRun(ctx, agentrun.Job{Run: agentrun.Run{Receipt: receipt, DefinitionID: "a", WorkerID: worker}, Owner: owner}, "pod")
	if err != nil || !bound || !reflect.DeepEqual(version.NativeTools, []string{"read"}) || version.Skills["daily-report"] != customruntime.SkillDirMarker("daily-report") ||
		len(version.Tools) != 0 || len(version.MCPTools) != 0 {
		t.Fatalf("A received another revision's authority: %+v, %v", version, err)
	}

	denied := mcp
	denied.Policy = "deny"
	p, err := s.PublishProfile(ctx, owner, "c", 1, agentrun.ProfileContent{
		Name: "Denied capabilities", Model: "offline/model", SystemInstructions: "Answer without tools.",
		ProfileCapabilities: agentrun.ProfileCapabilities{Tools: []string{wire.ReportTool},
			ToolPolicies: map[string]string{wire.ReportTool: "deny"}, MCPTools: []wire.MCPToolRef{denied}},
	})
	if err != nil {
		t.Fatal(err)
	}
	scope.RunCapabilities.Report, scope.RunCapabilities.CustomMCPConfigured = false, false
	scope.RunCapabilities.PolicyOverrides = true
	scope.DefinitionFilter = "c"
	menu, err := agentrun.New(s, nil, nil).Definitions(ctx, scope)
	if err != nil || len(menu) != 1 || menu[0].DefinitionID != "c" || len(menu[0].Commands) != 1 || menu[0].Commands[0].Name != "compact" {
		t.Fatalf("denied capabilities polluted the menu or blocked the profile: %+v, %v", menu, err)
	}
	receipt, fresh, err = s.AcceptConversationRun(ctx, scope, "", agentrun.ConversationInput{DefinitionID: "c", MessageID: "chat", WorkspaceID: "repo", Input: "hello"}, true)
	if err != nil || !fresh {
		t.Fatalf("denied capabilities blocked ordinary chat: %+v, %v", receipt, err)
	}
	version, bound, err = s.BindAgentRun(ctx, agentrun.Job{Run: agentrun.Run{Receipt: receipt, DefinitionID: "c", WorkerID: worker, VolumeUID: "volume"}, Owner: owner}, "pod")
	run, runErr := s.GetAgentRun(ctx, owner, receipt.RunID)
	if err != nil || runErr != nil || !bound || version.ContentID != p.ContentID || version.ToolPolicies[wire.ReportTool] != "deny" ||
		!reflect.DeepEqual(version.MCPTools, []wire.MCPToolRef{denied}) || run.VolumeUID != "" {
		t.Fatalf("bound denied selections or report volume = %+v, %+v; %v, %v", version, run, err, runErr)
	}
}

func TestLegacyV2InlineSkillsRemainEditableAndNormalizeToDirMarker(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	const owner = "u-legacy-v2"
	const legacyBody = "Write a concise daily report from the supplied work record. Separate completed work, blockers and next actions. Mark missing evidence explicitly; do not invent activity."
	if _, err := s.db.ExecContext(ctx, `INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES(?,'alice','',0,1,1)`, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO agent_run_definitions(owner_user_id,definition_id,revision,profile_name,model,system_instructions,content_id,runtime_version,native_tools,tools,tool_policies,skills,mcp_tools)
		VALUES(?,'legacy-v2',1,'Legacy V2','offline/model','Original.','old-digest','ap-custom/v2','["read"]','[]','{}',?,'[]')`,
		owner, `{"daily-report":"`+legacyBody+`"}`); err != nil {
		t.Fatal(err)
	}

	// Case 1: PublishProfile omitting skills (inherits legacy inline body via WithDefaults).
	r2, err := s.PublishProfile(ctx, owner, "legacy-v2", 1, agentrun.ProfileContent{
		Name: "Legacy V2", Model: "offline/model-2", SystemInstructions: "Updated instructions.",
	})
	if err != nil || r2.Revision != 2 || r2.Skills["daily-report"] != customruntime.SkillDirMarker("daily-report") {
		t.Fatalf("omitted skills edit on legacy v2 inline row failed: %+v, err=%v", r2, err)
	}

	// Case 2: Web UI editing Profile and submitting back the original legacy inline body.
	r3, err := s.PublishProfile(ctx, owner, "legacy-v2", 2, agentrun.ProfileContent{
		Name: "Legacy V2 Web", Model: "offline/model-3", SystemInstructions: "Web save.",
		ProfileCapabilities: agentrun.ProfileCapabilities{
			NativeTools: []string{"read"},
			Skills:      map[string]string{"daily-report": legacyBody},
		},
	})
	if err != nil || r3.Revision != 3 || r3.Skills["daily-report"] != customruntime.SkillDirMarker("daily-report") {
		t.Fatalf("explicit legacy v2 inline body submit failed: %+v, err=%v", r3, err)
	}
}
