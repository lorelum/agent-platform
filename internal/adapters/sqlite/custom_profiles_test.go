package sqlite

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lorelum/agent-platform/internal/agentrun"
	"github.com/lorelum/agent-platform/internal/apperr"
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
	if err != nil || len(history) != 2 || history[0] != updated || history[1] != current {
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
