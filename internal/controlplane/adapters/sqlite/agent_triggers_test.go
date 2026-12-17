package sqlite

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

func TestAgentScheduleTransactionsFencePauseAndRecordReleasedTarget(t *testing.T) {
	store := openTestStore(t)
	ctx := t.Context()
	const owner = "result-owner"
	const worker = "ctr-000000000010"
	if _, err := store.db.ExecContext(ctx, `INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES (?,?,'',0,1,1)`, owner, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO containers(id,name,framework,status,owner_user_id,custom_enabled) VALUES (?,'scheduler','omp','running',?,1)`, worker, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateProfile(ctx, owner, "daily", "", agentrun.ProfileContent{
		Name: "Daily", Model: "offline/demo", SystemInstructions: "Summarize",
		ProfileCapabilities: agentrun.ProfileCapabilities{Tools: []string{wire.ResultTool}, ToolPolicies: map[string]string{wire.ResultTool: "allow"}},
	}); err != nil {
		t.Fatal(err)
	}
	assignTestProfile(t, store, owner, worker, "daily")
	firstFold := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC)
	secondFold := firstFold.Add(time.Hour)
	afterFold := secondFold.Add(24 * time.Hour)
	cfg := agentrun.Schedule{TriggerTarget: agentrun.TriggerTarget{WorkerID: worker, DefinitionID: "daily", Enabled: true, RequiresResult: true},
		Input: "daily work", Cron: "30 1 * * *", Timezone: "America/New_York", NextDue: &firstFold}
	plan, err := store.SaveSchedule(ctx, owner, "", cfg)
	if err != nil {
		t.Fatal(err)
	}
	apply := func(row agentrun.Schedule, due, next time.Time, changed bool) {
		t.Helper()
		received, err := store.AcceptSchedule(ctx, row, due, nil, next, nil)
		if err != nil || received != changed {
			t.Fatalf("scan %s: accepted=%v error=%v", due, received, err)
		}
	}
	legacyCfg := cfg
	legacyCfg.Input = "/compact"
	service := agentrun.New(store, nil, slog.New(slog.DiscardHandler))
	for _, id := range []string{"", plan.ID} {
		if _, err := service.SaveSchedule(ctx, owner, id, legacyCfg); !errors.Is(err, apperr.ErrInvalid) {
			t.Fatalf("save first-turn compaction for schedule %q: %v", id, err)
		}
	}
	// Insert through storage to represent a plan saved before validation.
	legacy, err := store.SaveSchedule(ctx, owner, "", legacyCfg)
	if err != nil {
		t.Fatal(err)
	}
	apply(legacy, firstFold, secondFold, false)
	apply(legacy, firstFold, secondFold, false)
	persisted, err := store.Schedule(ctx, owner, legacy.ID)
	if err != nil || persisted.NextDue == nil || !persisted.NextDue.Equal(secondFold) {
		t.Fatalf("legacy next occurrence: %+v, %v", persisted, err)
	}
	history, err := store.Triggers(ctx, owner, "", legacy.ID, 0)
	if err != nil || len(history.Triggers) != 1 {
		t.Fatalf("legacy receipts: %+v, %v", history, err)
	}
	if rejected := history.Triggers[0]; rejected.Status != "not_dispatched" || rejected.Reason != agentrun.TriggerCompactionWithoutHistory ||
		rejected.RunID != "" || rejected.ConversationID != "" {
		t.Fatalf("invalid legacy receipt: %+v", rejected)
	}
	legacyCfg.Enabled = false
	disabled, err := service.SaveSchedule(ctx, owner, legacy.ID, legacyCfg)
	if err != nil || disabled.Enabled || disabled.NextDue != nil {
		t.Fatalf("disable legacy schedule: %+v, %v", disabled, err)
	}
	apply(persisted, secondFold, afterFold, false)
	history, err = store.Triggers(ctx, owner, "", legacy.ID, 0)
	if err != nil || len(history.Triggers) != 1 {
		t.Fatalf("stale scan after disable: %+v, %v", history, err)
	}
	legacyCfg.Enabled = true
	if _, err := service.SaveSchedule(ctx, owner, legacy.ID, legacyCfg); !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("re-enable legacy schedule: %v", err)
	}
	apply(plan, firstFold, secondFold, true)
	apply(plan, firstFold, secondFold, false)
	jobs, err := store.PendingAgentRuns(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].Input != cfg.Input {
		t.Fatalf("two plans produced %+v, %v; want only the normal Run once", jobs, err)
	}
	page, err := store.ListAgentRuns(ctx, owner, worker, "", 10)
	if err != nil || len(page.Items) != 1 || page.Items[0].TriggerKind != "schedule" {
		t.Fatalf("scheduled Run history: %+v, %v", page, err)
	}
	apply(plan, secondFold, afterFold, true)
	p, err := store.Triggers(ctx, owner, "", plan.ID, 0)
	if err != nil || len(p.Triggers) != 2 || p.Triggers[0].RunID == p.Triggers[1].RunID || p.Triggers[0].ConversationID == p.Triggers[1].ConversationID ||
		!p.Triggers[0].ScheduledAt.Equal(secondFold) || !p.Triggers[1].ScheduledAt.Equal(firstFold) {
		t.Fatalf("DST overlap receipts: %+v %v", p, err)
	}
	if err := store.SetProfileAssignment(ctx, owner, worker, "daily", false); err != nil {
		t.Fatal(err)
	}
	apply(plan, afterFold, afterFold.Add(time.Hour), false)
	p, err = store.Triggers(ctx, owner, "", plan.ID, 0)
	if err != nil || len(p.Triggers) != 3 || p.Triggers[0].Reason != "profile_not_assigned" || p.Triggers[0].RunID != "" {
		t.Fatalf("removed assignment receipt: %+v %v", p, err)
	}
	cfg.Enabled, cfg.NextDue = false, nil
	if _, err := store.SaveSchedule(ctx, owner, plan.ID, cfg); err != nil {
		t.Fatal(err)
	}
	apply(plan, afterFold, afterFold.Add(time.Hour), false)
	cfg.Enabled, cfg.NextDue = true, &afterFold
	if _, err := store.SaveSchedule(ctx, owner, plan.ID, cfg); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("resumed schedule for removed assignment: %v", err)
	}
	if err := store.SetProfileAssignment(ctx, owner, worker, "daily", true); err != nil {
		t.Fatal(err)
	}
	afterFold = afterFold.Add(time.Hour)
	cfg.NextDue = &afterFold
	resumed, err := store.SaveSchedule(ctx, owner, plan.ID, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if released, err := store.ConditionalRelease(ctx, worker); err != nil || !released {
		t.Fatalf("release: %t %v", released, err)
	}
	apply(resumed, afterFold, afterFold.Add(24*time.Hour), false)
	p, err = store.Triggers(ctx, owner, "", plan.ID, 0)
	if err != nil || len(p.Triggers) != 4 || p.Triggers[0].Reason != "worker_released" || p.Triggers[0].RunID != "" {
		t.Fatalf("released Worker receipt: %+v %v", p, err)
	}
	for _, tgr := range p.Triggers[2:] {
		r, err := store.GetAgentRun(ctx, owner, tgr.RunID)
		if err != nil || r.Status != agentrun.Cancelled || r.Failure != "release" || r.Revision != 0 {
			t.Fatalf("unbound released Run: %+v %v", r, err)
		}
	}
}

func TestAgentRunReleaseIntentSurvivesControlPlaneRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "release.db")
	store := openTestStoreAt(t, path)
	const owner, worker, originalPod = "result-owner", "ctr-000000000011", "original-pod"
	if _, err := store.db.ExecContext(ctx, `INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES (?,?,'',0,1,1)`, owner, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO containers(id,name,framework,status,owner_user_id,custom_enabled) VALUES (?,'release','omp','running',?,1)`, worker, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateProfile(ctx, owner, "daily", "", agentrun.ProfileContent{Name: "Daily", Model: "offline/demo", SystemInstructions: "Summarize"}); err != nil {
		t.Fatal(err)
	}
	assignTestProfile(t, store, owner, worker, "daily")
	if _, _, err := store.AcceptAgentRun(ctx, owner, agentrun.Submission{DefinitionID: "daily", WorkerID: worker, Input: "daily", RequestKey: "original"}, false); err != nil {
		t.Fatal(err)
	}
	jobs, err := store.PendingAgentRuns(ctx)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("pending accepted Run: %+v %v", jobs, err)
	}
	job := jobs[0]
	v, bound, err := store.BindAgentRun(ctx, job, originalPod)
	if err != nil || !bound {
		t.Fatalf("bind before release: %t %v", bound, err)
	}
	job.Status, job.Revision, job.PodUID = agentrun.Dispatching, v.Revision, originalPod
	if released, err := store.ConditionalDisableRelease(ctx, worker, originalPod); err != nil || !released {
		t.Fatalf("accept release: %t %v", released, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if pod, found, err := restarted.RunRelease(ctx, worker); err != nil || !found || pod != originalPod {
		t.Fatalf("persisted drain: pod=%q found=%t error=%v", pod, found, err)
	}
	if woke, err := restarted.ConditionalWake(ctx, worker); err != nil || woke {
		t.Fatalf("wake before drain: %t %v", woke, err)
	}
	if err := restarted.RecordAgentRun(ctx, job, agentrun.Failed, "", "late_start_response"); err != nil {
		t.Fatal(err)
	}
	if r, err := restarted.GetAgentRun(ctx, owner, job.RunID); err != nil || r.Status != agentrun.Dispatching {
		t.Fatalf("late dispatch owned the release transition: %+v %v", r, err)
	}
	draining, err := restarted.DrainingRuns(ctx, worker)
	if err != nil || len(draining) != 1 || draining[0].RunID != job.RunID {
		t.Fatalf("resumed drain jobs: %+v %v", draining, err)
	}
	if err := restarted.RecordAgentRun(ctx, draining[0], agentrun.Cancelled, "", "release"); err != nil {
		t.Fatal(err)
	}
	if r, err := restarted.GetAgentRun(ctx, owner, job.RunID); err != nil || r.Status != agentrun.Cancelled || r.Failure != "release" {
		t.Fatalf("drain observation not applied: %+v %v", r, err)
	}
}

func TestAgentScheduleStartupCoalescesMissedMinutesAndRunsTheCurrentMinute(t *testing.T) {
	store := openTestStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const owner, worker = "schedule-owner", "ctr-000000000012"
	if _, err := store.db.ExecContext(ctx, `INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES (?,?,'',0,1,1)`, owner, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO containers(id,name,framework,status,owner_user_id,custom_enabled) VALUES (?,'scheduler','omp','running',?,1)`, worker, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateProfile(ctx, owner, "daily", "", agentrun.ProfileContent{
		Name: "Daily", Model: "offline/demo", SystemInstructions: "Summarize",
		ProfileCapabilities: agentrun.ProfileCapabilities{Tools: []string{wire.ResultTool}, ToolPolicies: map[string]string{wire.ResultTool: "allow"}},
	}); err != nil {
		t.Fatal(err)
	}
	assignTestProfile(t, store, owner, worker, "daily")
	started := time.Now().UTC().Truncate(time.Minute)
	due := started.Add(-4 * time.Minute)
	cfg := agentrun.Schedule{TriggerTarget: agentrun.TriggerTarget{WorkerID: worker, DefinitionID: "daily", Enabled: true, RequiresResult: true},
		Input: "nightly work", Cron: "* * * * *", Timezone: "Asia/Shanghai", NextDue: &due}
	plan, err := store.SaveSchedule(ctx, owner, "", cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Run the production scheduler loop against SQLite. Leave dispatch stopped
	// so the assertion only concerns durable trigger intake.
	service := agentrun.New(store, &lostRunStart{}, slog.New(slog.DiscardHandler))
	done := make(chan struct{})
	go func() { defer close(done); service.ServeSchedules(ctx) }()
	defer func() { cancel(); <-done }()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		history, err := store.Triggers(ctx, owner, "", plan.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(history.Triggers) >= 2 {
			// Another due minute can legitimately arrive while the test runs.
			offline := history.Triggers[len(history.Triggers)-1]
			current := history.Triggers[len(history.Triggers)-2]
			if offline.Reason != "missed_while_offline" || offline.RunID != "" || !offline.ScheduledAt.Equal(due) ||
				offline.MissedUntil == nil || offline.MissedUntil.Before(started) ||
				current.RunID == "" || !current.ScheduledAt.Equal(*offline.MissedUntil) {
				t.Fatalf("startup receipts: %+v", history.Triggers)
			}
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no current-minute Run: %+v", history.Triggers)
		case <-tick.C:
		}
	}
}

func TestAgentScheduleUsesLatestResultSelection(t *testing.T) {
	store := openTestStore(t)
	ctx := t.Context()
	const owner, worker = "schedule-owner", "ctr-000000000019"
	if _, err := store.db.Exec(`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES ('schedule-owner','owner','',0,1,1);
		INSERT INTO containers(id,name,framework,status,owner_user_id,custom_enabled) VALUES ('ctr-000000000019','scheduler','omp','running','schedule-owner',1)`); err != nil {
		t.Fatal(err)
	}
	d := agentrun.ProfileContent{Name: "Daily", Model: "offline/demo", SystemInstructions: "Summarize",
		ProfileCapabilities: agentrun.ProfileCapabilities{Tools: []string{wire.ResultTool}, ToolPolicies: map[string]string{wire.ResultTool: "allow"}}}
	if _, err := store.CreateProfile(ctx, owner, "daily", "", d); err != nil {
		t.Fatal(err)
	}
	assignTestProfile(t, store, owner, worker, "daily")
	due := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cfg := agentrun.Schedule{TriggerTarget: agentrun.TriggerTarget{WorkerID: worker, DefinitionID: "daily", Enabled: true, RequiresResult: true},
		Input: "nightly work", Cron: "* * * * *", Timezone: "UTC", NextDue: &due}
	plan, err := store.SaveSchedule(ctx, owner, "", cfg)
	if err != nil {
		t.Fatal(err)
	}
	d.ToolPolicies[wire.ResultTool] = "ask"
	if _, err := store.PublishProfile(ctx, owner, "daily", 1, d); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveSchedule(ctx, owner, "", cfg); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("saved a result schedule with an interactive-only policy: %v", err)
	}
	if fresh, err := store.AcceptSchedule(ctx, plan, due, nil, due.Add(time.Minute), func(context.Context, agentrun.Scope) bool {
		t.Error("result-ineligible target probed Worker")
		return true
	}); err != nil || fresh {
		t.Fatalf("dispatched after losing result authority: %t, %v", fresh, err)
	}
	history, err := store.Triggers(ctx, owner, "", plan.ID, 0)
	if err != nil || len(history.Triggers) != 1 || history.Triggers[0].Reason != "result_policy_unavailable" || history.Triggers[0].RunID != "" {
		t.Fatalf("wrong result policy receipt: %+v, %v", history, err)
	}
}

func TestAgentScheduleOverrideProbesOnlyLiveAuthorizedOccurrence(t *testing.T) {
	ctx, store := t.Context(), openTestStore(t)
	const owner, worker = "schedule-owner", "ctr-000000000019"
	if _, err := store.db.Exec(`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES ('schedule-owner','owner','',0,1,1);
		INSERT INTO containers(id,name,framework,status,owner_user_id,custom_enabled) VALUES ('ctr-000000000019','scheduler','omp','running','schedule-owner',1)`); err != nil {
		t.Fatal(err)
	}
	profile := agentrun.ProfileContent{Name: "Daily", Model: "offline/demo", SystemInstructions: "Summarize",
		ProfileCapabilities: agentrun.ProfileCapabilities{Tools: []string{wire.ResultTool}, ToolPolicies: map[string]string{wire.ResultTool: "ask"}}}
	if _, err := store.CreateProfile(ctx, owner, "daily", "", profile); err != nil {
		t.Fatal(err)
	}
	assignTestProfile(t, store, owner, worker, "daily")
	due := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	next := due.Add(time.Minute)
	last := next.Add(time.Minute)
	cfg := agentrun.Schedule{TriggerTarget: agentrun.TriggerTarget{WorkerID: worker, DefinitionID: "daily", Enabled: true},
		Input: "nightly work", Cron: "* * * * *", Timezone: "UTC", NextDue: &due}
	plan, err := store.SaveSchedule(ctx, owner, "", cfg)
	if err != nil {
		t.Fatal(err)
	}
	check := func(due time.Time, missed *time.Time, next time.Time, probe agentrun.TriggerPolicyProbe, want bool) {
		t.Helper()
		if fresh, err := store.AcceptSchedule(ctx, plan, due, missed, next, probe); err != nil || fresh != want {
			t.Fatalf("schedule %s: accepted=%t, want %t, err=%v", due, fresh, want, err)
		}
	}
	noProbe := func(context.Context, agentrun.Scope) bool {
		t.Error("stale or offline occurrence probed Worker")
		return false
	}
	check(due, &next, next, noProbe, false)
	check(next, nil, last, func(_ context.Context, scope agentrun.Scope) bool {
		if scope.Owner != owner || scope.WorkerID != worker {
			t.Fatalf("wrong authenticated probe scope: %+v", scope)
		}
		return false
	}, false)
	check(next, nil, last, noProbe, false)
	history, err := store.Triggers(ctx, owner, "", plan.ID, 0)
	if err != nil || len(history.Triggers) != 2 || history.Triggers[0].Reason != agentrun.FailurePolicyOverridesUnavailable ||
		history.Triggers[0].RunID != "" {
		t.Fatalf("unsupported Worker admitted an occurrence: %+v, %v", history, err)
	}
	after := last.Add(time.Minute)
	check(last, nil, after, func(context.Context, agentrun.Scope) bool { return true }, true)
	check(after, nil, after.Add(time.Minute), func(ctx context.Context, _ agentrun.Scope) bool {
		// A concurrent scheduler edit must complete while the probe is in flight.
		cfg.Enabled, cfg.NextDue = false, nil
		if _, err := store.SaveSchedule(ctx, owner, plan.ID, cfg); err != nil {
			t.Fatal(err)
		}
		return true
	}, false)
	jobs, err := store.PendingAgentRuns(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].Input != cfg.Input {
		t.Fatalf("only the supported, current occurrence may create a Run: %+v, %v", jobs, err)
	}
}
