package sqlite

import (
	"database/sql"
	"encoding/json"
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
	('a','legacy-agent',1,'offline/old','original content','digest-one'),('a','legacy-agent',2,'offline/new','new content','digest-two'),('b','private',1,'offline/bob','private','digest-bob');
	INSERT INTO agent_conversations(id,owner_user_id,worker_id,definition_id,discovery_revision) VALUES ('conversation','a','both','legacy-agent',1);
	INSERT INTO agent_runs(id,conversation_id,owner_user_id,request_key,worker_id,definition_id,input,status,revision,report) VALUES
	('run','conversation','a','submitted','both','legacy-agent','input','succeeded',1,'saved result');`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = before.Exec(`INSERT INTO agent_conversations(id,owner_user_id,worker_id,definition_id,discovery_revision)
	VALUES ('retiring-conversation','b','omp','private',2);
	INSERT INTO agent_runs(id,conversation_id,owner_user_id,request_key,worker_id,definition_id,input,status,revision,report)
	VALUES ('retiring-run','retiring-conversation','b','retiring-key','omp','private','input','running',1,'retained result');
	INSERT INTO agent_run_artifacts(run_id,artifact_id,name,size,sha256)
	VALUES ('retiring-run','artifact','result.md',16,'retained-digest');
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
		INSERT INTO custom_agent_assignments(worker_id,definition_id) VALUES('paused','legacy-agent')`); err != nil {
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
	if err != nil || len(saved) != 1 || saved[0].ProfileID != "legacy-agent" {
		t.Fatalf("schema-45 dormant assignment lost on upgrade: %+v, err=%v", saved, err)
	}
	for _, tc := range []struct{ owner, worker, id string }{{"a", "both", "legacy-agent"}, {"b", "omp", "private"}, {"a", "codex", ""}} {
		enabled, err := s.RuntimeEnabled(ctx, tc.owner, tc.worker)
		if err != nil || enabled != (tc.id != "") {
			t.Fatalf("migration worker %s enabled=%t, %v", tc.worker, enabled, err)
		}
		rows, err := s.ProfileAssignments(ctx, tc.owner, tc.worker, "")
		if err != nil || tc.id == "" && len(rows) != 0 || tc.id != "" && (len(rows) != 1 || rows[0].ProfileID != tc.id || rows[0].Source != "legacy") {
			t.Fatalf("migration assignments %s: %+v, %v", tc.worker, rows, err)
		}
	}
	legacy, err := s.GetProfile(ctx, "a", "legacy-agent", 1)
	if err != nil || legacy.ThinkingLevel != "" || legacy.ContentID != "digest-one" {
		t.Fatalf("migration changed omitted thinking level or content binding: %+v, %v", legacy, err)
	}
	official, err := s.ListProfiles(ctx, "a", "official")
	if err != nil || len(official) != 0 {
		t.Fatalf("unexpected official presets: %+v, %v", official, err)
	}
	run, err := s.GetAgentRun(ctx, "a", "run")
	if err != nil || run.ContentID != "digest-one" || run.Revision != 1 || run.Result != "saved result" || run.ObservedRuntimeVersion != "" {
		t.Fatalf("historical binding or result lost: %+v, %v", run, err)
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
	retained, err := reopened.GetAgentRun(ctx, "b", "retiring-run")
	if err != nil || retained.Revision != 1 || retained.ContentID != "digest-bob" || retained.Result != "retained result" ||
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

func TestCustomResultMigration52UpgradePreservesRunsAndTriggers(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "pre-52.db")
	before, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = before.Close() })
	goose.SetBaseFS(migrationsFS)
	if err := goose.SetDialect("sqlite"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(before, "migrations", 51); err != nil {
		t.Fatal(err)
	}
	const owner = "u-mig52"
	const worker = "ctr-000000000052"
	const ruleID = "11111111-1111-4111-8111-111111111111"
	const schedID = "22222222-2222-4222-8222-222222222222"
	const convID = "33333333-3333-4333-8333-333333333333"
	const runOK = "44444444-4444-4444-8444-444444444444"
	const runFail = "55555555-5555-4555-8555-555555555555"
	const convPending = "66666666-6666-4666-8666-666666666666"
	const runPending = "77777777-7777-4777-8777-777777777777"
	pre52Def := agentrun.Definition{
		Model:              "offline/demo",
		SystemInstructions: "Write result.",
		Tools:              []string{"save_report"},
		NativeTools:        []string{"read"},
		ToolPolicies:       map[string]string{"save_report": "allow"},
		RuntimeVersion:     customruntime.Version,
	}
	wantContentID := pre52Def.ContentID()
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES (?,'mig52','',0,1,1)`, []any{owner}},
		{`INSERT INTO containers(id,name,framework,status,owner_user_id,custom_enabled) VALUES (?,'mig-worker','omp','running',?,1)`, []any{worker, owner}},
		{`INSERT INTO agent_run_definitions(owner_user_id,definition_id,revision,profile_name,model,system_instructions,content_id,runtime_version,native_tools,tools,tool_policies,skills,mcp_tools)
			VALUES (?,'writer',1,'Writer','offline/demo','Write result.',?,?, '["read"]','["save_report"]','{"save_report":"allow"}','{}','[]')`, []any{owner, wantContentID, customruntime.Version}},
		{`INSERT INTO custom_agent_assignments(worker_id,definition_id) VALUES (?,'writer')`, []any{worker}},
		{`INSERT INTO agent_conversations(id,owner_user_id,worker_id,definition_id,discovery_revision) VALUES (?,?,?,'writer',1),(?,?,?,'writer',2)`, []any{convID, owner, worker, convPending, owner, worker}},
		{`INSERT INTO agent_runs(id,conversation_id,owner_user_id,request_key,worker_id,definition_id,input,status,revision,report,failure,source,mode) VALUES
			(?,?,?,'k-ok',?,'writer','go','succeeded',1,'final body','','trigger','unattended'),
			(?,?,?,'k-fail',?,'writer','go','failed',1,'','worker_save_report_unavailable','api','unattended'),
			(?,?,?,'k-pend',?,'writer','go','accepted',NULL,'','','trigger','unattended')`,
			[]any{runOK, convID, owner, worker, runFail, convID, owner, worker, runPending, convPending, owner, worker}},
		{`INSERT INTO agent_event_rules(id,owner_user_id,worker_id,definition_id,enabled,requires_report,source,event_type,input_template)
			VALUES (?,?,?,'writer',1,1,'ci','build','Run {{payload.id}}')`, []any{ruleID, owner, worker}},
		{`INSERT INTO agent_schedules(id,owner_user_id,worker_id,definition_id,enabled,requires_report,input,cron,timezone,next_due)
			VALUES (?,?,?,'writer',1,1,'scheduled task','0 9 * * *','UTC',unixepoch()+3600)`, []any{schedID, owner, worker}},
		{`INSERT INTO agent_triggers(owner_user_id,rule_id,source,event_id,payload_sha256,run_id,receipt) VALUES
			(?,?,'ci','ev-1','deadbeef',?, '{"id":"t1","ruleId":"` + ruleID + `","source":"ci","eventId":"ev-1","workerId":"` + worker + `","definitionId":"writer","requiresReport":true,"recordedAt":"2026-01-01T00:00:00Z","status":"accepted","conversationId":"` + convID + `","runId":"` + runOK + `"}'),
			(?,?,'ci','ev-2','deadbeef',NULL,'{"id":"t2","ruleId":"` + ruleID + `","source":"ci","eventId":"ev-2","workerId":"` + worker + `","definitionId":"writer","requiresReport":true,"recordedAt":"2026-01-01T00:01:00Z","status":"not_dispatched","reason":"report_policy_unavailable"}'),
			(?,?,'ci','ev-3','deadbeef',?, '{"id":"t3","ruleId":"` + ruleID + `","source":"ci","eventId":"ev-3","workerId":"` + worker + `","definitionId":"writer","requiresReport":true,"recordedAt":"2026-01-01T00:02:00Z","status":"accepted","conversationId":"` + convPending + `","runId":"` + runPending + `"}')`,
			[]any{owner, ruleID, runOK, owner, ruleID, owner, ruleID, runPending}},
	} {
		if _, err := before.Exec(stmt.query, stmt.args...); err != nil {
			t.Fatalf("seed %s: %v", stmt.query, err)
		}
	}
	if err := before.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	prof, err := s.GetProfile(ctx, owner, "writer", 1)
	if err != nil {
		t.Fatalf("get migrated profile: %v", err)
	}
	recomputed := agentrun.Definition{
		Model:              prof.Model,
		SystemInstructions: prof.SystemInstructions,
		Tools:              prof.Tools,
		NativeTools:        prof.NativeTools,
		ToolPolicies:       prof.ToolPolicies,
		Skills:             prof.Skills,
		MCPTools:           prof.MCPTools,
		RuntimeVersion:     prof.RuntimeVersion,
		ThinkingLevel:      string(prof.ThinkingLevel),
	}.ContentID()
	if prof.ContentID != wantContentID || recomputed != prof.ContentID {
		t.Fatalf("migration broke immutable definition digest: stored=%q recomputed=%q want=%q", prof.ContentID, recomputed, wantContentID)
	}
	if !reflect.DeepEqual(prof.Tools, []string{"save_report"}) || prof.ToolPolicies["save_report"] != "allow" {
		t.Fatalf("migration unexpectedly mutated historical definition: %+v", prof)
	}
	if customruntime.Inventory().Allows(wire.Manifest{
		NativeTools:  prof.NativeTools,
		Tools:        prof.Tools,
		ToolPolicies: prof.ToolPolicies,
		Skills:       prof.Skills,
		MCPTools:     prof.MCPTools,
	}) {
		t.Fatalf("pre-52 save_report definition must fail new runtime capability validation until republished")
	}
	gotOK, err := s.GetAgentRun(ctx, owner, runOK)
	if err != nil || gotOK.Result != "final body" {
		t.Fatalf("migrated succeeded Run = %+v, err=%v", gotOK, err)
	}
	gotFail, err := s.GetAgentRun(ctx, owner, runFail)
	if err != nil || gotFail.Failure != agentrun.FailureSaveResultUnavailable {
		t.Fatalf("migrated failed Run = %+v, err=%v", gotFail, err)
	}
	rules, err := s.EventRules(ctx, owner)
	if err != nil || len(rules) != 1 || !rules[0].RequiresResult {
		t.Fatalf("migrated event rules = %+v, err=%v", rules, err)
	}
	schedules, err := s.Schedules(ctx, owner)
	if err != nil || len(schedules) != 1 || !schedules[0].RequiresResult {
		t.Fatalf("migrated schedules = %+v, err=%v", schedules, err)
	}
	triggers, err := s.Triggers(ctx, owner, ruleID, "", 0)
	if err != nil || len(triggers.Triggers) != 3 {
		t.Fatalf("migrated triggers = %+v, err=%v", triggers, err)
	}
	if !triggers.Triggers[1].RequiresResult || triggers.Triggers[1].Reason != "result_policy_unavailable" {
		t.Fatalf("migrated trigger receipt = %+v", triggers.Triggers[1])
	}
	pending, err := s.PendingAgentRuns(ctx)
	if err != nil || len(pending) != 1 || pending[0].RunID != runPending || !pending[0].RequiresResult {
		t.Fatalf("migrated pending Run = %+v, err=%v", pending, err)
	}
}

func TestCustomProfileOfficialRowCannotBeDeletedAndSupportsDerivation(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	_, err := s.db.Exec(`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES('a','alice','',0,1,1);
	INSERT INTO agent_run_definitions(owner_user_id,definition_id,revision,model,system_instructions,content_id,profile_name,runtime_version,official_version,tools,tool_policies)
	VALUES('a','official-sample',1,'offline/v1','official instructions','official-digest','Official Sample',?,'1','["save_result"]','{"save_result":"allow"}');`, customruntime.Version)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteProfile(ctx, "a", "official-sample", 1); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("deleted official profile row: %v", err)
	}
	derived, err := s.CreateProfile(ctx, "a", "my-copy", "official-sample", agentrun.ProfileContent{
		Name: "My Copy", Model: "offline/v1", SystemInstructions: "custom instructions",
	})
	if err != nil || derived.Source != "mine" || !reflect.DeepEqual(derived.Tools, []string{wire.ResultTool}) || derived.ToolPolicies[wire.ResultTool] != "allow" {
		t.Fatalf("derived from official row: %+v, %v", derived, err)
	}
}

func TestCustomProfileMigration49UpgradeAndDowngradeGuard(t *testing.T) {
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
		VALUES('a','historical',1,'offline/old','original text','bound-content','Historical','ap-custom/v1','high');`); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p, err := s.GetProfile(ctx, "a", "historical", 1)
	if err != nil || p.ContentID != "bound-content" || p.ThinkingLevel != "high" || p.SystemInstructions != "original text" {
		t.Fatalf("migration changed pre-49 row: %+v, %v", p, err)
	}
	if err := goose.DownTo(db, "migrations", 48); err != nil {
		t.Fatal(err)
	}
	var runtime, content, thinking, text string
	if err := db.QueryRow(`SELECT runtime_version,content_id,thinking_level,system_instructions FROM agent_run_definitions WHERE definition_id='historical'`).
		Scan(&runtime, &content, &thinking, &text); err != nil || runtime != "ap-custom/v1" || content != "bound-content" || thinking != "high" || text != "original text" {
		t.Fatalf("rollback changed pre-49 row: %q %q %q %q, %v", runtime, content, thinking, text, err)
	}
	if err := goose.Up(db, "migrations"); err != nil {
		t.Fatal(err)
	}
	v2, err := s.CreateProfile(ctx, "a", "modern", "", agentrun.ProfileContent{
		Name: "Modern", Model: "offline/new", SystemInstructions: "new text",
		ProfileCapabilities: agentrun.ProfileCapabilities{NativeTools: []string{"read"}},
	})
	if err != nil || v2.RuntimeVersion != customruntime.Version {
		t.Fatalf("create v2 profile after upgrade: %+v, %v", v2, err)
	}
	if err := goose.DownTo(db, "migrations", 48); err == nil {
		t.Fatal("downgrade silently discarded published v2 capability state")
	}
}

func TestCustomProfileSelectionsShapeDirectoryAndBoundRevision(t *testing.T) {
	s := openTestStore(t)
	ctx := t.Context()
	const owner, worker = "a", "ctr-000000000019"
	const testMCPSource = "mcp-111111111111111111111111"
	if _, err := s.db.Exec(`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES ('a','alice','',0,1,1);
		INSERT INTO containers(id,name,framework,status,owner_user_id,custom_enabled) VALUES ('ctr-000000000019','worker','omp','running','a',1)`); err != nil {
		t.Fatal(err)
	}
	mcp := wire.MCPToolRef{SourceID: testMCPSource, ToolName: "lookup", Policy: "allow"}
	second := wire.MCPToolRef{SourceID: testMCPSource, ToolName: "search", Policy: "ask"}
	seedV2 := func(id string, rev int64, caps agentrun.ProfileCapabilities) agentrun.Profile {
		t.Helper()
		caps = caps.Explicit()
		d := agentrun.Definition{
			Model: "offline/model", SystemInstructions: "Use the selected tools.",
			NativeTools: caps.NativeTools, Tools: caps.Tools, ToolPolicies: caps.ToolPolicies,
			Skills: caps.Skills, MCPTools: caps.MCPTools, RuntimeVersion: customruntime.Version,
		}
		nativeJSON, _ := json.Marshal(d.NativeTools)
		toolsJSON, _ := json.Marshal(d.Tools)
		policiesJSON, _ := json.Marshal(d.ToolPolicies)
		skillsJSON, _ := json.Marshal(d.Skills)
		mcpJSON, _ := json.Marshal(d.MCPTools)
		if _, err := s.db.ExecContext(ctx, `INSERT INTO agent_run_definitions(owner_user_id,definition_id,revision,profile_name,model,system_instructions,content_id,runtime_version,official_version,thinking_level,native_tools,tools,tool_policies,skills,mcp_tools)
			VALUES(?,?,?,?,?,?,?,?,'','',?,?,?,?,?)`,
			owner, id, rev, id, d.Model, d.SystemInstructions, d.ContentID(), d.RuntimeVersion,
			string(nativeJSON), string(toolsJSON), string(policiesJSON), string(skillsJSON), string(mcpJSON)); err != nil {
			t.Fatal(err)
		}
		return agentrun.Profile{
			ProfileSummary:      agentrun.ProfileSummary{ID: id, Name: id, Source: "mine", Revision: rev, Model: d.Model, ContentID: d.ContentID()},
			SystemInstructions:  d.SystemInstructions,
			ProfileCapabilities: caps,
			RuntimeVersion:      d.RuntimeVersion,
		}
	}
	for _, tc := range []struct {
		id   string
		caps agentrun.ProfileCapabilities
	}{
		{"a", agentrun.ProfileCapabilities{NativeTools: []string{"read"}, Skills: map[string]string{"sample-skill": customruntime.SkillDirMarker("sample-skill")}}},
		{"b", agentrun.ProfileCapabilities{NativeTools: []string{"bash"}, Tools: []string{wire.ResultTool}, ToolPolicies: map[string]string{wire.ResultTool: "allow"}, MCPTools: []wire.MCPToolRef{mcp}}},
		{"c", agentrun.ProfileCapabilities{}},
		{"d", agentrun.ProfileCapabilities{NativeTools: []string{"write"}, Skills: map[string]string{"triage-notes": customruntime.SkillDirMarker("triage-notes")}, MCPTools: []wire.MCPToolRef{second}}},
	} {
		p := seedV2(tc.id, 1, tc.caps)
		saved, err := s.GetProfile(ctx, owner, tc.id, 1)
		if err != nil || saved.ContentID != p.ContentID || !reflect.DeepEqual(saved.ProfileCapabilities, p.ProfileCapabilities) {
			t.Fatalf("profile %s lost its revision selection: %+v, %v", tc.id, saved, err)
		}
		assignTestProfile(t, s, owner, worker, tc.id)
	}
	scope := agentrun.Scope{Owner: owner, WorkerID: worker, RunCapabilities: agentrun.RunCapabilities{
		SaveResult: true, CommandsV2: true, SkillDirs: true, PolicyOverrides: true,
		CustomRuntimeVersion: customruntime.Version, CustomMCPConfigured: true,
	}}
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
	want := map[string][]string{
		"a": {"compact", "tool:read", "skill:sample-skill"},
		"b": {"compact", "tool:bash", "tool:save_result", "mcp:" + mcp.SourceID + ":" + mcp.ToolName},
		"c": {"compact"},
		"d": {"compact", "tool:write", "skill:triage-notes", "mcp:" + second.SourceID + ":" + second.ToolName},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("command directories = %v, want %v", got, want)
	}
	receipt, fresh, err := s.AcceptConversationRun(ctx, scope, "", agentrun.ConversationInput{DefinitionID: "a", MessageID: "first", WorkspaceID: "repo", Input: "summarize"}, true)
	if err != nil || !fresh {
		t.Fatalf("accept A: %+v, %v", receipt, err)
	}
	version, bound, err := s.BindAgentRun(ctx, agentrun.Job{Run: agentrun.Run{Receipt: receipt, DefinitionID: "a", WorkerID: worker}, Owner: owner}, "pod")
	if err != nil || !bound || !reflect.DeepEqual(version.NativeTools, []string{"read"}) || version.Skills["sample-skill"] != customruntime.SkillDirMarker("sample-skill") ||
		len(version.Tools) != 0 || len(version.MCPTools) != 0 {
		t.Fatalf("A received another revision's authority: %+v, %v", version, err)
	}

	denied := mcp
	denied.Policy = "deny"
	p := seedV2("c", 2, agentrun.ProfileCapabilities{
		Tools:        []string{wire.ResultTool},
		ToolPolicies: map[string]string{wire.ResultTool: "deny"},
		MCPTools:     []wire.MCPToolRef{denied},
	})
	scope.RunCapabilities.SaveResult, scope.RunCapabilities.CustomMCPConfigured = false, false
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
	if err != nil || runErr != nil || !bound || version.ContentID != p.ContentID || version.ToolPolicies[wire.ResultTool] != "deny" ||
		!reflect.DeepEqual(version.MCPTools, []wire.MCPToolRef{denied}) || run.VolumeUID != "" {
		t.Fatalf("bound denied selections or result volume = %+v, %+v; %v, %v", version, run, err, runErr)
	}
}
