package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	environment "github.com/lorelum/agent-platform/internal/controlplane/environment"
	apperr "github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

func openResidentTestStore(t *testing.T) *Store {
	t.Helper()
	return openTestStoreAt(t, filepath.Join(t.TempDir(), "resident.db"))
}

func releaseCandidate(tag string) environment.ResidentCombination {
	return environment.ResidentCombination{Base: environment.ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: tag}, Agents: map[string]environment.ResidentImage{"codex": {Repository: "ghcr.io/example/codex-assets", Tag: tag}}}
}

func residentTarget(t *testing.T, c environment.Container) environment.K8sRefs {
	t.Helper()
	var refs environment.K8sRefs
	if err := json.Unmarshal([]byte(c.K8sRefsJSON), &refs); err != nil {
		t.Fatal(err)
	}
	return refs
}

func TestResidentCreatePinsWholeCandidateAndReplay(t *testing.T) {
	ctx := context.Background()
	s := openResidentTestStore(t)
	request := &environment.Container{ID: "resident", Name: "resident", Framework: "codex"}
	if _, _, err := s.CreateContainerIdempotent(ctx, &usecase.CreateEnvironmentInput{Container: *request, ResidentAgents: []string{"codex"}}, "original", "hash", 0); !errors.Is(err, environment.ErrResidentCandidateUnavailable) {
		t.Fatalf("missing candidate: %v", err)
	}
	original := releaseCandidate("baseline-v3.0")
	original.WorkerSkillsVersion = "1"
	original.OMPCustomImageVolumeVersion = "1"
	if err := s.SetResidentCandidate(ctx, original); err != nil {
		t.Fatal(err)
	}
	// Simulate reading a candidate registered by baseline-v2.58.
	if _, err := s.db.ExecContext(ctx, `UPDATE resident_candidate SET combination_json=json_set(combination_json,'$.customOmpVersion','1') WHERE singleton=1`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateContainerIdempotent(ctx, &usecase.CreateEnvironmentInput{Container: *request}, "empty-agents", "hash", 0); !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("empty agents selected a default: %v", err)
	}
	input := &usecase.CreateEnvironmentInput{Container: *request, ResidentAgents: []string{"codex"}}
	if _, _, err := s.CreateContainerIdempotent(ctx, input, "original", "hash", 0); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("accepted bridge candidate without Central: %v", err)
	}
	input.CentralEnabled = true
	first, replay, err := s.CreateContainerIdempotent(ctx, input, "original", "hash", 0)
	if err != nil || replay {
		t.Fatalf("create: %v %v", replay, err)
	}
	if got := residentTarget(t, first); !reflect.DeepEqual(got.Combination, &original) || got.VolumeClaims["workspace"] != "resident-workspace" || got.IdentitySecret != "resident-paseo-identity" || len(got.PVCs) != 0 {
		t.Fatalf("incomplete accepted target: %+v", got)
	}
	invalid := releaseCandidate("baseline-v4.0")
	delete(invalid.Agents, "codex")
	if err := s.SetResidentCandidate(ctx, invalid); !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("half publication accepted: %v", err)
	}
	if got, err := s.GetResidentCandidate(ctx); err != nil || !reflect.DeepEqual(got, original) {
		t.Fatalf("previous candidate lost: %+v %v", got, err)
	}
	if err := s.SetResidentCandidate(ctx, releaseCandidate("baseline-v5.0")); err != nil {
		t.Fatal(err)
	}
	// Candidate disappears after admission: replay still succeeds without it.
	if _, err := s.db.Exec(`DELETE FROM resident_candidate`); err != nil {
		t.Fatal(err)
	}
	again, replay, err := s.CreateContainerIdempotent(ctx, &usecase.CreateEnvironmentInput{Container: environment.Container{ID: "unused", Name: "resident", Framework: "codex"}, ResidentAgents: []string{"codex"}}, "original", "hash", 1)
	if err != nil || !replay || again.ID != first.ID || !reflect.DeepEqual(residentTarget(t, again).Combination, &original) {
		t.Fatalf("replay changed accepted target: %+v %v %v", again, replay, err)
	}
	if _, _, err := s.CreateContainerIdempotent(ctx, &usecase.CreateEnvironmentInput{Container: *request, ResidentAgents: []string{"codex"}}, "original", "different", 0); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("different replay: %v", err)
	}
}

func TestResidentCandidateConcurrentReadNeverMixesBatches(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "atomic.db")
	writer := openTestStoreAt(t, path)
	reader, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if err := writer.SetResidentCandidate(ctx, releaseCandidate("baseline-v1.0")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 2; i < 42; i++ {
			if err := writer.SetResidentCandidate(ctx, releaseCandidate(fmt.Sprintf("baseline-v%d.0", i))); err != nil {
				errs <- err
				return
			}
		}
	}()
	for range 80 {
		combination, err := reader.GetResidentCandidate(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if combination.Base.Tag != combination.Agents["codex"].Tag {
			t.Fatalf("cross-batch candidate: %+v", combination)
		}
	}
	wg.Wait()
	select {
	case err := <-errs:
		t.Fatal(err)
	default:
	}
}

func TestResidentUpdateTargetSurvivesRestartAndNewCandidate(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "interrupted.db")
	s := openTestStoreAt(t, path)
	initial := releaseCandidate("baseline-v1.0")
	if err := s.SetResidentCandidate(ctx, initial); err != nil {
		t.Fatal(err)
	}
	c, _, err := s.CreateContainerIdempotent(ctx, &usecase.CreateEnvironmentInput{Container: environment.Container{ID: "fixed", Name: "fixed", Framework: "codex"}, ResidentAgents: []string{"codex"}}, "create", "hash", 0)
	if err != nil {
		t.Fatal(err)
	}
	refs := residentTarget(t, c)
	refs.Complete = true
	if err := s.SetK8sRefs(ctx, c.ID, refs); err != nil {
		t.Fatal(err)
	}
	if err := s.SetContainerStatus(ctx, c.ID, "running"); err != nil {
		t.Fatal(err)
	}
	target := releaseCandidate("baseline-v2.0")
	if err := s.SetResidentCandidate(ctx, target); err != nil {
		t.Fatal(err)
	}
	req := usecase.ResidentUpdate{Key: "update", Target: target, Mode: usecase.RejectIfBusy}
	accepted, replay, err := s.AcceptResidentUpdate(ctx, c.ID, req, "running")
	if err != nil || replay {
		t.Fatalf("update: %+v %v %v", accepted, replay, err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE resident_updates SET target_json=json_set(target_json,'$.combination.customOmpVersion','1') WHERE container_id=? AND idempotency_key=?`, c.ID, "update"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetResidentCandidate(ctx, releaseCandidate("baseline-v3.0")); err != nil {
		t.Fatal(err)
	}
	got, replay, err := s.AcceptResidentUpdate(ctx, c.ID, req, "running")
	if err != nil || !replay || !reflect.DeepEqual(residentTarget(t, got).Combination, &target) {
		t.Fatalf("interrupted update changed target: %+v %v %v", got, replay, err)
	}
	changed := req
	changed.Revision = 1
	if _, _, err := s.AcceptResidentUpdate(ctx, c.ID, changed, "running"); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("key reused with new revision: %v", err)
	}
	changed.Key, changed.Revision = "stale", 0
	if _, _, err := s.AcceptResidentUpdate(ctx, c.ID, changed, "running"); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("stale CAS accepted: %v", err)
	}
	// Neither catalog refs writes nor lifecycle state changes may replace the target.
	refs = residentTarget(t, got)
	refs.Combination = nil
	if err := s.SetK8sRefs(ctx, c.ID, refs); err != nil {
		t.Fatal(err)
	}
	if err := s.SetContainerStatus(ctx, c.ID, "released"); err != nil {
		t.Fatal(err)
	}
	next, _, err := s.AcceptResidentUpdate(ctx, c.ID, usecase.ResidentUpdate{Key: "new-update", Revision: 1, Target: releaseCandidate("baseline-v3.0"), Mode: usecase.RejectIfBusy}, "released")
	if err != nil || next.Status != "released" || residentTarget(t, next).Combination.Base.Tag != "baseline-v3.0" {
		t.Fatalf("released update: %+v %v", next, err)
	}
	// An older retry reports its accepted snapshot, but does not undo a newer operation.
	old, replay, err := s.AcceptResidentUpdate(ctx, c.ID, req, "released")
	if err != nil || !replay || residentTarget(t, old).Combination.Base.Tag != "baseline-v2.0" {
		t.Fatalf("old replay: %+v %v", old, err)
	}
	latest, err := s.GetContainer(ctx, c.ID)
	if err != nil || residentTarget(t, latest).Combination.Base.Tag != "baseline-v3.0" {
		t.Fatalf("old retry reverted newer target: %+v %v", latest, err)
	}
	// A historical Codex-only target proves the request did not select OMP:
	// an explicit selection would necessarily have added it to that target.
	historical, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "legacy-update.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer historical.Close()
	migrations, err := migrationProvider(historical)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.UpTo(ctx, 17); err != nil {
		t.Fatal(err)
	}
	if _, err := historical.Exec(`INSERT INTO containers(id,name,framework,status) VALUES(?,?,'codex','released')`, c.ID, c.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := historical.Exec(`INSERT INTO resident_updates(container_id,idempotency_key,maintenance,target_json,revision) VALUES(?,?,?,?,?)`, c.ID, "update", false, old.K8sRefsJSON, 1); err != nil {
		t.Fatal(err)
	}
	ambiguous := residentTarget(t, old)
	ambiguous.Combination.Agents["omp"] = environment.ResidentImage{Repository: "ghcr.io/example/omp-assets", Tag: "baseline-v2.0"}
	ambiguousRaw, err := json.Marshal(ambiguous)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := historical.ExecContext(ctx, `INSERT INTO resident_updates(container_id,idempotency_key,maintenance,target_json,revision) VALUES(?,?,?,?,?)`, c.ID, "historical-omp", false, string(ambiguousRaw), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.Up(ctx); err != nil {
		t.Fatal(err)
	}
	s = &Store{db: historical}
	if replayed, replay, err := s.ReplayResidentUpdate(ctx, c.ID, req); err != nil || !replay || residentTarget(t, replayed).Combination.Base.Tag != "baseline-v2.0" {
		t.Fatalf("migration broke provable Codex-only retry: replay=%v err=%v", replay, err)
	}
	req.Mode = usecase.ForceUpdate
	if _, _, err := s.ReplayResidentUpdate(ctx, c.ID, req); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("legacy receipt matched force: %v", err)
	}
	req = usecase.ResidentUpdate{Key: "historical-omp", Target: *ambiguous.Combination, Mode: usecase.RejectIfBusy}
	if replayed, replay, err := s.ReplayResidentUpdate(ctx, c.ID, req); err != nil || !replay || replayed.K8sRefsJSON != string(ambiguousRaw) {
		t.Fatalf("historical accepted OMP target lost: replay=%v err=%v", replay, err)
	}
}

func TestLegacyFactsCannotAuthorizeOnePieceUpdate(t *testing.T) {
	ctx := context.Background()
	s := openResidentTestStore(t)
	if err := s.SetResidentCandidate(ctx, releaseCandidate("baseline-v3.0")); err != nil {
		t.Fatal(err)
	}
	refs := environment.K8sRefs{Deployment: "old", Service: "old-service", ConfigMap: "old-config", Complete: true, VolumeClaims: map[string]string{"workspace": "data-a", "codex-home": "data-b", "paseo-home": "data-c"}, IdentitySecret: "old-paseo-identity", LegacyFacts: &environment.ResidentFacts{Image: "ghcr.io/example/old-worker:baseline-v1.0", Evidence: "external:verified-backup"}}
	raw, err := json.Marshal(refs)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterEnvironment(ctx, &environment.Container{ID: "old", Name: "old", Framework: "codex", Status: "released", K8sRefsJSON: string(raw)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AcceptResidentUpdate(ctx, "old", usecase.ResidentUpdate{Key: "ordinary", Target: releaseCandidate("baseline-v3.0"), Mode: usecase.RejectIfBusy}, "released"); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("implicit legacy switch: %v", err)
	}
	unchanged, err := s.GetContainer(ctx, "old")
	if err != nil || unchanged.K8sRefsJSON != string(raw) || unchanged.DesiredRevision != 0 || unchanged.Status != "released" {
		t.Fatalf("unsupported update changed original resources: %+v %v", unchanged, err)
	}
}

func TestResidentUpdateReturnsAcceptedRecoveryState(t *testing.T) {
	ctx := context.Background()
	s := openResidentTestStore(t)
	if err := s.SetResidentCandidate(ctx, releaseCandidate("baseline-v1.0")); err != nil {
		t.Fatal(err)
	}
	c, _, err := s.CreateContainerIdempotent(ctx, &usecase.CreateEnvironmentInput{Container: environment.Container{ID: "recover", Name: "recover", Framework: "codex"}, ResidentAgents: []string{"codex"}}, "create", "hash", 0)
	if err != nil {
		t.Fatal(err)
	}
	refs := residentTarget(t, c)
	refs.Complete = true
	if err := s.SetK8sRefs(ctx, c.ID, refs); err != nil {
		t.Fatal(err)
	}
	if err := s.SetContainerFailure(ctx, c.ID, environment.FailureReasonReadyTimeout); err != nil {
		t.Fatal(err)
	}
	accepted, _, err := s.AcceptResidentUpdate(ctx, c.ID, usecase.ResidentUpdate{Key: "recover-update", Target: releaseCandidate("baseline-v1.0"), Mode: usecase.RejectIfBusy}, "failed")
	if err != nil {
		t.Fatal(err)
	}
	if accepted.Status != "creating" || accepted.FailureReason != "" {
		t.Fatalf("accepted recovery reports stale failure: status=%s reason=%s", accepted.Status, accepted.FailureReason)
	}
}

func TestResidentUpdateSerializesWithRunAndAuditsForce(t *testing.T) {
	s := openTestStore(t)
	const id = "ctr-000000000001"
	ctx := accounts.WithAccess(t.Context(), accounts.Access{ActorID: "operator", OwnerID: "owner"})
	if _, err := s.db.Exec(`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES ('owner','owner','',0,1,1)`); err != nil {
		t.Fatal(err)
	}
	initial := releaseCandidate("baseline-v1.0")
	refs, err := environment.CreationRefs(id, initial, "", false)
	if err != nil {
		t.Fatal(err)
	}
	refs.Complete = true
	raw, err := json.Marshal(refs)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO containers(id,name,framework,status,owner_user_id,custom_enabled,k8s_refs_json) VALUES (?,?,'codex','running','owner',1,?)`, id, id, string(raw)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateProfile(ctx, "owner", "summary", "", agentrun.ProfileContent{Name: "Summary", Model: "offline/summary", SystemInstructions: "summarize"}); err != nil {
		t.Fatal(err)
	}
	assignTestProfile(t, s, "owner", id, "summary")
	req := usecase.ResidentUpdate{Key: "change", Mode: usecase.RejectIfBusy, Target: releaseCandidate("baseline-v2.0")}
	if err := s.SetResidentCandidate(ctx, req.Target); err != nil {
		t.Fatal(err)
	}
	scope := agentrun.Scope{Owner: "owner", WorkerID: id, PodUID: "pod-accepted", RunCapabilities: agentrun.RunCapabilities{CustomRuntimeVersion: customruntime.Version}}
	input := agentrun.ConversationInput{DefinitionID: "summary", WorkspaceID: "work", MessageID: "request", Input: "summarize"}
	// Hold the actual Run admission open so the update cannot read a stale zero.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	run, fresh, err := acceptConversationRunTx(ctx, tx, scope, "", input, "manual", true)
	if err != nil || !fresh {
		t.Fatalf("accept run: %v, %v", fresh, err)
	}
	wait, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, _, err := s.AcceptResidentUpdate(wait, id, req, "running"); !errors.Is(err, apperr.ErrOperationBusy) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("writer timeout should report a known rejection: %v", err)
	}
	out := make(chan error, 1)
	go func() {
		_, _, err := s.AcceptResidentUpdate(ctx, id, req, "running")
		out <- err
	}()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-out; !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("accepted Run did not block update: %v", err)
	}
	for _, status := range []string{"dispatching", "running"} {
		if _, err := s.db.Exec(`UPDATE agent_runs SET status=? WHERE id=?`, status, run.RunID); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.AcceptResidentUpdate(ctx, id, req, "running"); !errors.Is(err, apperr.ErrConflict) {
			t.Fatalf("%s: %v", status, err)
		}
	}
	req.Mode = usecase.ForceUpdate
	if _, err := s.db.Exec(`CREATE TRIGGER reject_force BEFORE INSERT ON resident_updates WHEN NEW.mode='force' BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AcceptResidentUpdate(ctx, id, req, "running"); err == nil {
		t.Fatal("accepted without audit")
	}
	c, err := s.GetContainer(ctx, id)
	if err != nil || c.DesiredRevision != 0 || c.K8sRefsJSON != string(raw) {
		t.Fatalf("changed after rejected audit: %+v %v", c, err)
	}
	if _, err := s.db.Exec(`DROP TRIGGER reject_force`); err != nil {
		t.Fatal(err)
	}
	if _, replay, err := s.AcceptResidentUpdate(ctx, id, req, "running"); err != nil || replay {
		t.Fatalf("force: %v %v", replay, err)
	}
	input.MessageID = "second"
	if _, _, err := s.AcceptConversationRun(ctx, scope, "", input, true); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ActiveResidentRuns(ctx, id); err != nil || n != 2 {
		t.Fatalf("force changed Run state: %d %v", n, err)
	}
	if c, replay, err := s.AcceptResidentUpdate(ctx, id, req, "running"); err != nil || !replay || c.DesiredRevision != 1 {
		t.Fatalf("retry: %+v %v %v", c, replay, err)
	}
	req.Mode = usecase.RejectIfBusy
	if _, _, err := s.ReplayResidentUpdate(ctx, id, req); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("force replay changed mode: %v", err)
	}
	var actor, mode string
	var count int
	if err := s.db.QueryRow(`SELECT actor_user_id,mode,active_run_count FROM resident_updates WHERE container_id=?`, id).Scan(&actor, &mode, &count); err != nil || actor != "operator" || mode != "force" || count != 1 {
		t.Fatalf("audit: %q %q %d %v", actor, mode, count, err)
	}
}

func TestResidentCandidateCorruptionIsNotAdmissionError(t *testing.T) {
	ctx := context.Background()
	s := openResidentTestStore(t)
	if err := s.SetResidentCandidate(ctx, releaseCandidate("baseline-v1.0")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE resident_candidate SET combination_json='{"base":{"repository":"invalid","tag":"latest"},"agents":{}}'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetResidentCandidate(ctx); err == nil || errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("stored corruption must be a dependency failure, not a client input error: %v", err)
	}
}

func TestStorageLayoutPinnedProtectedAndPreservedAcrossUpdates(t *testing.T) {
	ctx := context.Background()
	s := openResidentTestStore(t)
	// Candidate intentionally has NO bridge capability fields: CentralEnabled alone decides v2.
	candidate := environment.ResidentCombination{
		Base: environment.ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: "baseline-v1.0"},
		Agents: map[string]environment.ResidentImage{
			"codex": {Repository: "ghcr.io/example/codex-assets", Tag: "baseline-v1.0"},
			"omp":   {Repository: "ghcr.io/example/omp-assets", Tag: "baseline-v1.0"},
		},
	}
	if err := s.SetResidentCandidate(ctx, candidate); err != nil {
		t.Fatal(err)
	}

	// Non-Bridge creation stays legacy (omitted storageLayoutVersion, includes paseo-home).
	legacy, _, err := s.CreateContainerIdempotent(ctx, &usecase.CreateEnvironmentInput{
		Container:      environment.Container{ID: "ctr-legacy-1", Name: "legacy", Framework: "codex"},
		ResidentAgents: []string{"codex"},
		CentralEnabled: false,
	}, "k-legacy", "h-legacy", 0)
	if err != nil {
		t.Fatal(err)
	}
	legacyRefs := residentTarget(t, legacy)
	if legacyRefs.StorageLayoutVersion != environment.StorageLayoutLegacy || legacyRefs.VolumeClaims["paseo-home"] != "ctr-legacy-1-paseo" {
		t.Fatalf("non-bridge creation changed legacy layout: %+v", legacyRefs)
	}

	// Bridge creation fixes v2 layout and omits paseo-home for codex/omp/both.
	for _, tc := range []struct {
		id     string
		agents []string
		wantN  int
	}{
		{"ctr-v2-codex", []string{"codex"}, 3},
		{"ctr-v2-omp", []string{"omp"}, 3},
		{"ctr-v2-both", []string{"codex", "omp"}, 4},
	} {
		created, _, err := s.CreateContainerIdempotent(ctx, &usecase.CreateEnvironmentInput{
			Container:      environment.Container{ID: tc.id, Name: tc.id, Framework: tc.agents[0]},
			ResidentAgents: tc.agents,
			CentralEnabled: true,
		}, "k-"+tc.id, "h-"+tc.id, 0)
		if err != nil {
			t.Fatalf("%s create: %v", tc.id, err)
		}
		got := residentTarget(t, created)
		if got.StorageLayoutVersion != environment.StorageLayoutV2 {
			t.Fatalf("%s storageLayoutVersion = %q, want %q", tc.id, got.StorageLayoutVersion, environment.StorageLayoutV2)
		}
		if _, hasPaseo := got.VolumeClaims["paseo-home"]; hasPaseo {
			t.Fatalf("%s v2 must not register paseo-home: %+v", tc.id, got.VolumeClaims)
		}
		if len(got.VolumeClaims) != tc.wantN {
			t.Fatalf("%s volumeClaims count = %d, want %d (%+v)", tc.id, len(got.VolumeClaims), tc.wantN, got.VolumeClaims)
		}
	}

	// SetK8sRefs SQL guard: reject conflicting layout or opposite-layout VolumeClaims
	// without contaminating stored rows, while allowing matching complete write-back.
	v2Claims := map[string]string{"workspace": legacy.ID + "-workspace", "codex-home": legacy.ID + "-codex", "worker-content": legacy.ID + "-worker-content"}
	attemptUpgrade := legacyRefs
	attemptUpgrade.Complete = true
	attemptUpgrade.StorageLayoutVersion = environment.StorageLayoutV2
	attemptUpgrade.VolumeClaims = v2Claims
	if err := s.SetK8sRefs(ctx, legacy.ID, attemptUpgrade); !errors.Is(err, environment.ErrSpecDrift) {
		t.Fatalf("SetK8sRefs accepted v2 upgrade on legacy row: %v", err)
	}
	// Legacy version tag with v2-shaped VolumeClaims (missing paseo-home), empty
	// claim, or renamed paseo-home claim must also fail without altering stored refs.
	attemptDropPaseo := legacyRefs
	attemptDropPaseo.Complete = true
	attemptDropPaseo.VolumeClaims = v2Claims
	if err := s.SetK8sRefs(ctx, legacy.ID, attemptDropPaseo); !errors.Is(err, environment.ErrSpecDrift) {
		t.Fatalf("SetK8sRefs accepted legacy write-back missing paseo-home: %v", err)
	}
	attemptEmptyPaseo := legacyRefs
	attemptEmptyPaseo.Complete = true
	attemptEmptyPaseo.VolumeClaims = map[string]string{"workspace": legacy.ID + "-workspace", "codex-home": legacy.ID + "-codex", "paseo-home": "", "worker-content": legacy.ID + "-worker-content"}
	if err := s.SetK8sRefs(ctx, legacy.ID, attemptEmptyPaseo); !errors.Is(err, environment.ErrSpecDrift) {
		t.Fatalf("SetK8sRefs accepted legacy write-back with empty paseo-home: %v", err)
	}
	attemptRenamePaseo := legacyRefs
	attemptRenamePaseo.Complete = true
	attemptRenamePaseo.VolumeClaims = map[string]string{"workspace": legacy.ID + "-workspace", "codex-home": legacy.ID + "-codex", "paseo-home": "other-paseo-pvc", "worker-content": legacy.ID + "-worker-content"}
	if err := s.SetK8sRefs(ctx, legacy.ID, attemptRenamePaseo); !errors.Is(err, environment.ErrSpecDrift) {
		t.Fatalf("SetK8sRefs accepted legacy write-back renaming paseo-home: %v", err)
	}
	// Empty failure write-back (e.g. failed render before bundle refs exist) must not clear stored legacy roles.
	if err := s.SetK8sRefs(ctx, legacy.ID, environment.K8sRefs{Source: "provisioned"}); !errors.Is(err, environment.ErrSpecDrift) {
		t.Fatalf("SetK8sRefs accepted empty failure write-back clearing paseo-home: %v", err)
	}
	reloadedLegacy, err := s.GetContainer(ctx, legacy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := residentTarget(t, reloadedLegacy); got.StorageLayoutVersion != environment.StorageLayoutLegacy || got.VolumeClaims["paseo-home"] != "ctr-legacy-1-paseo" || got.Complete {
		t.Fatalf("rejected SetK8sRefs contaminated legacy row: %+v", got)
	}
	legacyRefs.Complete = true
	if err := s.SetK8sRefs(ctx, legacy.ID, legacyRefs); err != nil {
		t.Fatalf("matching legacy SetK8sRefs failed: %v", err)
	}

	v2Row, err := s.GetContainer(ctx, "ctr-v2-codex")
	if err != nil {
		t.Fatal(err)
	}
	v2Orig := residentTarget(t, v2Row)
	legacyClaimsForV2 := map[string]string{"workspace": v2Row.ID + "-workspace", "codex-home": v2Row.ID + "-codex", "paseo-home": v2Row.ID + "-paseo", "worker-content": v2Row.ID + "-worker-content"}
	attemptDowngrade := v2Orig
	attemptDowngrade.Complete = true
	attemptDowngrade.StorageLayoutVersion = environment.StorageLayoutLegacy
	attemptDowngrade.VolumeClaims = legacyClaimsForV2
	if err := s.SetK8sRefs(ctx, v2Row.ID, attemptDowngrade); !errors.Is(err, environment.ErrSpecDrift) {
		t.Fatalf("SetK8sRefs accepted legacy downgrade on v2 row: %v", err)
	}
	attemptInjectPaseo := v2Orig
	attemptInjectPaseo.Complete = true
	attemptInjectPaseo.VolumeClaims = legacyClaimsForV2
	if err := s.SetK8sRefs(ctx, v2Row.ID, attemptInjectPaseo); !errors.Is(err, environment.ErrSpecDrift) {
		t.Fatalf("SetK8sRefs accepted v2 write-back carrying paseo-home: %v", err)
	}
	reloadedV2, err := s.GetContainer(ctx, v2Row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := residentTarget(t, reloadedV2); got.StorageLayoutVersion != environment.StorageLayoutV2 || got.VolumeClaims["paseo-home"] != "" || got.Complete {
		t.Fatalf("rejected SetK8sRefs contaminated v2 row: %+v", got)
	}
	v2Orig.Complete = true
	if err := s.SetK8sRefs(ctx, v2Row.ID, v2Orig); err != nil {
		t.Fatalf("matching v2 SetK8sRefs failed: %v", err)
	}

	// Unknown layout rejected by SetK8sRefs and AcceptResidentUpdate.
	bad := v2Orig
	bad.StorageLayoutVersion = "99"
	if err := s.SetK8sRefs(ctx, v2Row.ID, bad); !errors.Is(err, environment.ErrSpecDrift) {
		t.Fatalf("SetK8sRefs accepted unknown layout: %v", err)
	}

	// Explicit whole-group update preserves each instance's original layout.
	nextCandidate := candidate
	nextCandidate.Base.Tag = "baseline-v2.0"
	nextCandidate.Agents = map[string]environment.ResidentImage{
		"codex": {Repository: "ghcr.io/example/codex-assets", Tag: "baseline-v2.0"},
		"omp":   {Repository: "ghcr.io/example/omp-assets", Tag: "baseline-v2.0"},
	}
	if err := s.SetResidentCandidate(ctx, nextCandidate); err != nil {
		t.Fatal(err)
	}
	codexTarget, err := nextCandidate.ForAgents([]string{"codex"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetContainerStatus(ctx, legacy.ID, "running"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetContainerStatus(ctx, v2Row.ID, "running"); err != nil {
		t.Fatal(err)
	}
	updatedLegacy, _, err := s.AcceptResidentUpdate(ctx, legacy.ID, usecase.ResidentUpdate{Key: "upd-legacy", Revision: 0, Target: codexTarget, Mode: usecase.RejectIfBusy}, "running")
	if err != nil {
		t.Fatal(err)
	}
	if got := residentTarget(t, updatedLegacy); got.StorageLayoutVersion != environment.StorageLayoutLegacy || got.VolumeClaims["paseo-home"] == "" {
		t.Fatalf("explicit update changed legacy storage layout: %+v", got)
	}
	updatedV2, _, err := s.AcceptResidentUpdate(ctx, v2Row.ID, usecase.ResidentUpdate{Key: "upd-v2", Revision: 0, Target: codexTarget, Mode: usecase.RejectIfBusy}, "running")
	if err != nil {
		t.Fatal(err)
	}
	if got := residentTarget(t, updatedV2); got.StorageLayoutVersion != environment.StorageLayoutV2 || got.VolumeClaims["paseo-home"] != "" {
		t.Fatalf("explicit update changed v2 storage layout: %+v", got)
	}

	// Corrupted unknown layout in DB is rejected by AcceptResidentUpdate.
	if _, err := s.db.ExecContext(ctx, `UPDATE containers SET k8s_refs_json=json_set(k8s_refs_json,'$.storageLayoutVersion','99') WHERE id=?`, v2Row.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AcceptResidentUpdate(ctx, v2Row.ID, usecase.ResidentUpdate{Key: "upd-bad-layout", Revision: 1, Target: codexTarget, Mode: usecase.RejectIfBusy}, "running"); !errors.Is(err, apperr.ErrConflict) || !errors.Is(err, environment.ErrSpecDrift) {
		t.Fatalf("AcceptResidentUpdate accepted unknown layout: %v", err)
	}
}
