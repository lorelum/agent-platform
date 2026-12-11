package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	apperr "github.com/lorelum/agent-platform/internal/apperr"
	controlplane "github.com/lorelum/agent-platform/internal/controlplane"
	environment "github.com/lorelum/agent-platform/internal/environment"
	workerimage "github.com/lorelum/agent-platform/internal/image"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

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
	s := freshImageStore(t)
	request := &environment.Container{ID: "resident", Name: "resident", Framework: "codex"}
	if _, _, err := s.CreateContainerIdempotent(ctx, &controlplane.CreateEnvironmentInput{Container: *request, ResidentAgents: []string{"codex"}}, "original", "hash", 0); !errors.Is(err, workerimage.ErrFrameworkImageUnavailable) {
		t.Fatalf("missing candidate: %v", err)
	}
	original := releaseCandidate("baseline-v3.0")
	original.WorkerSkillsVersion = "1"
	if err := s.SetResidentCandidate(ctx, original); err != nil {
		t.Fatal(err)
	}
	// Simulate reading a candidate registered by baseline-v2.58.
	if _, err := s.db.ExecContext(ctx, `UPDATE resident_candidate SET combination_json=json_set(combination_json,'$.customOmpVersion','1') WHERE singleton=1`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateContainerIdempotent(ctx, &controlplane.CreateEnvironmentInput{Container: *request}, "empty-agents", "hash", 0); !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("empty agents selected a default: %v", err)
	}
	input := &controlplane.CreateEnvironmentInput{Container: *request, ResidentAgents: []string{"codex"}}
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
	again, replay, err := s.CreateContainerIdempotent(ctx, &controlplane.CreateEnvironmentInput{Container: environment.Container{ID: "unused", Name: "resident", Framework: "codex"}, ResidentAgents: []string{"codex"}}, "original", "hash", 1)
	if err != nil || !replay || again.ID != first.ID || !reflect.DeepEqual(residentTarget(t, again).Combination, &original) {
		t.Fatalf("replay changed accepted target: %+v %v %v", again, replay, err)
	}
	if _, _, err := s.CreateContainerIdempotent(ctx, &controlplane.CreateEnvironmentInput{Container: *request, ResidentAgents: []string{"codex"}}, "original", "different", 0); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("different replay: %v", err)
	}
}

func TestResidentCandidateConcurrentReadNeverMixesBatches(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "atomic.db")
	writer, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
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
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	initial := releaseCandidate("baseline-v1.0")
	if err := s.SetResidentCandidate(ctx, initial); err != nil {
		t.Fatal(err)
	}
	c, _, err := s.CreateContainerIdempotent(ctx, &controlplane.CreateEnvironmentInput{Container: environment.Container{ID: "fixed", Name: "fixed", Framework: "codex"}, ResidentAgents: []string{"codex"}}, "create", "hash", 0)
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
	accepted, replay, err := s.AcceptResidentUpdate(ctx, c.ID, "update", 0, target)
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
	got, replay, err := s.AcceptResidentUpdate(ctx, c.ID, "update", 0, target)
	if err != nil || !replay || !reflect.DeepEqual(residentTarget(t, got).Combination, &target) {
		t.Fatalf("interrupted update changed target: %+v %v %v", got, replay, err)
	}
	if _, _, err := s.AcceptResidentUpdate(ctx, c.ID, "update", 1, target); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("key reused with new revision: %v", err)
	}
	if _, _, err := s.AcceptResidentUpdate(ctx, c.ID, "stale", 0, target); !errors.Is(err, apperr.ErrConflict) {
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
	next, _, err := s.AcceptResidentUpdate(ctx, c.ID, "new-update", 1, releaseCandidate("baseline-v3.0"))
	if err != nil || next.Status != "released" || residentTarget(t, next).Combination.Base.Tag != "baseline-v3.0" {
		t.Fatalf("released update: %+v %v", next, err)
	}
	// An older retry reports its accepted snapshot, but does not undo a newer operation.
	old, replay, err := s.AcceptResidentUpdate(ctx, c.ID, "update", 0, target)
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
	if replayed, replay, err := s.ReplayResidentUpdate(ctx, c.ID, "update", 0, target); err != nil || !replay || residentTarget(t, replayed).Combination.Base.Tag != "baseline-v2.0" {
		t.Fatalf("migration broke provable Codex-only retry: replay=%v err=%v", replay, err)
	}
	if replayed, replay, err := s.ReplayResidentUpdate(ctx, c.ID, "historical-omp", 0, *ambiguous.Combination); err != nil || !replay || replayed.K8sRefsJSON != string(ambiguousRaw) {
		t.Fatalf("historical accepted OMP target lost: replay=%v err=%v", replay, err)
	}
}

func TestLegacyFactsCannotAuthorizeOnePieceUpdate(t *testing.T) {
	ctx := context.Background()
	s := freshImageStore(t)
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
	if _, _, err := s.AcceptResidentUpdate(ctx, "old", "ordinary", 0, releaseCandidate("baseline-v3.0")); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("implicit legacy switch: %v", err)
	}
	unchanged, err := s.GetContainer(ctx, "old")
	if err != nil || unchanged.K8sRefsJSON != string(raw) || unchanged.DesiredRevision != 0 || unchanged.Status != "released" {
		t.Fatalf("unsupported update changed original resources: %+v %v", unchanged, err)
	}
}

func TestResidentUpdateReturnsAcceptedRecoveryState(t *testing.T) {
	ctx := context.Background()
	s := freshImageStore(t)
	if err := s.SetResidentCandidate(ctx, releaseCandidate("baseline-v1.0")); err != nil {
		t.Fatal(err)
	}
	c, _, err := s.CreateContainerIdempotent(ctx, &controlplane.CreateEnvironmentInput{Container: environment.Container{ID: "recover", Name: "recover", Framework: "codex"}, ResidentAgents: []string{"codex"}}, "create", "hash", 0)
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
	accepted, _, err := s.AcceptResidentUpdate(ctx, c.ID, "recover-update", 0, releaseCandidate("baseline-v1.0"))
	if err != nil {
		t.Fatal(err)
	}
	if accepted.Status != "creating" || accepted.FailureReason != "" {
		t.Fatalf("accepted recovery reports stale failure: status=%s reason=%s", accepted.Status, accepted.FailureReason)
	}
}

func TestResidentCandidateCorruptionIsNotAdmissionError(t *testing.T) {
	ctx := context.Background()
	s := freshImageStore(t)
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
