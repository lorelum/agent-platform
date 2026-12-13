package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	execution "github.com/lorelum/agent-platform/internal/controlplane/execution"
	apperr "github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

const (
	testInput    = int64(100)
	testReserved = int64(1000)
)

func openExecutionStore(t *testing.T, path string) *Store {
	t.Helper()
	return openTestStoreAt(t, path)
}

func reopenExecutionStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func testExecution(caller, key, hash string) execution.Execution {
	return execution.Execution{
		ID: "exe-" + caller + "-" + key, CallerID: caller, IdempotencyKey: key, RequestHash: hash,
		EnvironmentName: "task", EnvironmentImage: "img@sha256:1", RuntimeImage: "rt@sha256:2",
		Protocols: []string{"responses"}, Models: []string{"m"}, MaxRequests: 10, MaxConcurrent: 2,
		InputSHA256: "abc", InputBytes: testInput, ReservedArtifact: testReserved, CreatedAt: execution.FormatTime(time.Now()),
	}
}

var roomy = execution.ExecutionAdmission{MaxActive: 100, CapacityBytes: 1 << 30}

func TestAcceptExecutionIdempotencyScope(t *testing.T) {
	s := openExecutionStore(t, filepath.Join(t.TempDir(), "a.db"))
	ctx := t.Context()
	first, created, err := s.AcceptExecution(ctx, testExecution("bench", "k", "h1"), roomy)
	if err != nil || !created {
		t.Fatalf("first: %v created=%v", err, created)
	}
	again := testExecution("bench", "k", "h1")
	again.ID = "exe-other"
	replay, created, err := s.AcceptExecution(ctx, again, roomy)
	if err != nil || created || replay.ID != first.ID {
		t.Fatalf("replay: %+v created=%v err=%v", replay, created, err)
	}
	if _, _, err := s.AcceptExecution(ctx, testExecution("bench", "k", "h2"), roomy); !errors.Is(err, execution.ErrIdempotencyConflict) {
		t.Fatalf("different content: %v", err)
	}
	other, created, err := s.AcceptExecution(ctx, testExecution("someone-else", "k", "h2"), roomy)
	if err != nil || !created || other.ID == first.ID {
		t.Fatalf("same key under another caller must be a new execution: %+v %v", other, err)
	}
	if _, err := s.GetExecution(ctx, "someone-else", first.ID); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("cross-caller read: %v", err)
	}
}

func TestExecutionAdmissionLimitsAndAccounting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	s := openExecutionStore(t, path)
	ctx := t.Context()
	// 容量恰好容纳两个：每个 = 输入 + 产物预留。
	adm := execution.ExecutionAdmission{MaxActive: 2, CapacityBytes: 2 * (testInput + testReserved)}
	for _, k := range []string{"a", "b"} {
		if _, _, err := s.AcceptExecution(ctx, testExecution("c", k, k), adm); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.AcceptExecution(ctx, testExecution("c", "x", "x"), adm); !errors.Is(err, execution.ErrConcurrencyFull) {
		t.Fatalf("concurrency: %v", err)
	}
	if _, _, err := s.AcceptExecution(ctx, testExecution("c", "x", "x"), execution.ExecutionAdmission{MaxActive: 3, CapacityBytes: adm.CapacityBytes}); !errors.Is(err, execution.ErrStorageFull) {
		t.Fatalf("capacity: %v", err)
	}

	// 取消：终止并释放产物预留，只剩输入占用。
	if _, applied, err := s.TerminateExecution(ctx, "exe-c-a", execution.Termination{At: execution.FormatTime(time.Now()), Source: "cp", Reason: "cancelled"}, "cancelled"); err != nil || !applied {
		t.Fatalf("cancel: %v applied=%v", err, applied)
	}
	active, used, err := s.ExecutionAccounting(ctx)
	if err != nil || active != 1 || used != 2*testInput+testReserved {
		t.Fatalf("after cancel active=%d used=%d err=%v", active, used, err)
	}
	// 写入失败（没有 SetExecutionArtifact）与过期都不使记账偏离；重启后由 DB 重建出相同数值。
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2 := reopenExecutionStore(t, path)
	active2, used2, err := s2.ExecutionAccounting(ctx)
	if err != nil || active2 != active || used2 != used {
		t.Fatalf("after restart active=%d used=%d err=%v", active2, used2, err)
	}
}

func TestExecutionAccountingFollowsArtifactLifecycle(t *testing.T) {
	s := openExecutionStore(t, filepath.Join(t.TempDir(), "a.db"))
	ctx := t.Context()
	e := testExecution("c", "k", "h")
	if _, _, err := s.AcceptExecution(ctx, e, roomy); err != nil {
		t.Fatal(err)
	}
	used := func() int64 {
		t.Helper()
		_, n, err := s.ExecutionAccounting(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if used() != testInput+testReserved {
		t.Fatalf("accepted: %d", used())
	}
	// 终止但收集尚无结论：预留保持，避免产物写入时容量被他人占走。
	exit := 0
	if _, _, err := s.TerminateExecution(ctx, e.ID, execution.Termination{At: execution.FormatTime(time.Now()), Source: "kubelet", Reason: "exited", ExitCode: &exit}, ""); err != nil {
		t.Fatal(err)
	}
	if used() != testInput+testReserved {
		t.Fatalf("terminated, not collected: %d", used())
	}
	if err := s.SetExecutionArtifact(ctx, e.ID, 300, "sha"); err != nil {
		t.Fatal(err)
	}
	if used() != testInput+300 {
		t.Fatalf("artifact available: %d", used())
	}
	if err := s.SetExecutionArtifact(ctx, e.ID, 1, "other"); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("second artifact outcome: %v", err)
	}
	if err := s.FailExecutionArtifact(ctx, e.ID, "collect_failed"); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("fail after available: %v", err)
	}
	if err := s.SetExecutionArtifact(ctx, "missing", 1, "x"); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("missing execution: %v", err)
	}
}

func TestExecutionArtifactIndependentOfTermination(t *testing.T) {
	s := openExecutionStore(t, filepath.Join(t.TempDir(), "a.db"))
	ctx := t.Context()
	if _, _, err := s.AcceptExecution(ctx, testExecution("c", "k", "h"), roomy); err != nil {
		t.Fatal(err)
	}
	exit := 0
	got, applied, err := s.TerminateExecution(ctx, "exe-c-k", execution.Termination{At: execution.FormatTime(time.Now()), Source: "wrapper", Reason: "exited", ExitCode: &exit}, "")
	if err != nil || !applied {
		t.Fatal(err)
	}
	if got.Termination.Source != "wrapper" || got.Termination.ExitCode == nil || *got.Termination.ExitCode != 0 {
		t.Fatalf("fact: %+v", got.Termination)
	}
	if err := s.FailExecutionArtifact(ctx, "exe-c-k", "collect_failed"); err != nil {
		t.Fatal(err)
	}
	got, err = s.GetExecution(ctx, "c", "exe-c-k")
	if err != nil || got.Termination.Reason != "exited" || got.Artifact.State != execution.ArtifactUnavailable || got.Artifact.Reason != "collect_failed" {
		t.Fatalf("termination and artifact must be independent: %+v %v", got, err)
	}
}

func TestExecutionTerminationFactIsImmutable(t *testing.T) {
	s := openExecutionStore(t, filepath.Join(t.TempDir(), "a.db"))
	ctx := t.Context()
	if _, _, err := s.AcceptExecution(ctx, testExecution("c", "k", "h"), roomy); err != nil {
		t.Fatal(err)
	}
	kill := 137
	first, applied, err := s.TerminateExecution(ctx, "exe-c-k", execution.Termination{At: "2026-01-01T00:00:00.000Z", Source: "kubelet", Reason: "oom_killed", ExitCode: &kill, Signal: "SIGKILL", OOM: true}, "")
	if err != nil || !applied {
		t.Fatalf("first: %v", err)
	}
	for _, again := range []execution.Termination{
		{Source: "cp", Reason: "cancelled"},
		{Source: "kubelet", Reason: "exited"},
	} {
		again.At = "2026-02-02T00:00:00.000Z"
		got, applied, err := s.TerminateExecution(ctx, "exe-c-k", again, "cancelled")
		if err != nil || applied || got.Termination.Reason != "oom_killed" || got.Termination.Source != "kubelet" || !got.Termination.OOM ||
			got.Termination.At != first.Termination.At || got.Termination.ExitCode == nil || *got.Termination.ExitCode != 137 || got.Termination.Signal != "SIGKILL" {
			t.Fatalf("rewrite: applied=%v err=%v got=%+v", applied, err, got.Termination)
		}
		if got.Artifact.Reason != execution.ArtifactNotCollected {
			t.Fatalf("losing writer changed artifact reason: %+v", got.Artifact)
		}
	}
	// 库层兜底：绕过应用层条件更新直接改写也被拒绝。
	if _, err := s.db.ExecContext(ctx, `UPDATE executions SET term_reason = 'cancelled' WHERE id = 'exe-c-k'`); err == nil {
		t.Fatal("direct rewrite of the termination fact must fail")
	}
	if _, _, err := s.TerminateExecution(ctx, "missing", execution.Termination{At: "t", Source: "cp", Reason: "cancelled"}, ""); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
}

func TestExecutionTerminationRaceHasOneWinner(t *testing.T) {
	s := openExecutionStore(t, filepath.Join(t.TempDir(), "a.db"))
	ctx := t.Context()
	if _, _, err := s.AcceptExecution(ctx, testExecution("c", "k", "h"), roomy); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	winners := 0
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			source, reason := "cp", "cancelled"
			if i%2 == 0 {
				source, reason = "kubelet", "exited"
			}
			_, applied, err := s.TerminateExecution(ctx, "exe-c-k", execution.Termination{At: execution.FormatTime(time.Now()), Source: source, Reason: reason}, "")
			if err != nil {
				t.Error(err)
			}
			if applied {
				mu.Lock()
				winners++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if winners != 1 {
		t.Fatalf("winners=%d", winners)
	}
}

func TestAcceptExecutionConcurrentAdmission(t *testing.T) {
	ctx := context.Background()
	run := func(t *testing.T, n int, adm execution.ExecutionAdmission, key func(int) string) (created, rejected int, ids map[string]bool) {
		s := openExecutionStore(t, filepath.Join(t.TempDir(), "a.db"))
		var wg sync.WaitGroup
		var mu sync.Mutex
		ids = map[string]bool{}
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				e := testExecution("c", key(i), key(i))
				e.ID = fmt.Sprintf("exe-%d", i)
				got, made, err := s.AcceptExecution(ctx, e, adm)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case errors.Is(err, execution.ErrConcurrencyFull), errors.Is(err, execution.ErrStorageFull):
					rejected++
				case err != nil:
					t.Error(err)
				default:
					ids[got.ID] = true
					if made {
						created++
					}
				}
			}()
		}
		wg.Wait()
		return created, rejected, ids
	}
	distinct := func(i int) string { return fmt.Sprintf("k%d", i) }
	t.Run("active limit", func(t *testing.T) {
		created, rejected, _ := run(t, 24, execution.ExecutionAdmission{MaxActive: 4, CapacityBytes: 1 << 30}, distinct)
		if created != 4 || rejected != 20 {
			t.Fatalf("created=%d rejected=%d", created, rejected)
		}
	})
	t.Run("capacity", func(t *testing.T) {
		created, rejected, _ := run(t, 24, execution.ExecutionAdmission{MaxActive: 100, CapacityBytes: 3*(testInput+testReserved) + 5}, distinct)
		if created != 3 || rejected != 21 {
			t.Fatalf("created=%d rejected=%d", created, rejected)
		}
	})
	t.Run("same key", func(t *testing.T) {
		created, rejected, ids := run(t, 24, roomy, func(int) string { return "same" })
		if created != 1 || rejected != 0 || len(ids) != 1 {
			t.Fatalf("created=%d rejected=%d ids=%d", created, rejected, len(ids))
		}
	})
}

func TestExecutionRetentionQueries(t *testing.T) {
	s := openExecutionStore(t, filepath.Join(t.TempDir(), "a.db"))
	ctx := t.Context()
	for _, k := range []string{"old", "fresh", "running"} {
		if _, _, err := s.AcceptExecution(ctx, testExecution("c", k, k), roomy); err != nil {
			t.Fatal(err)
		}
	}
	term := func(id, at string) {
		t.Helper()
		if _, _, err := s.TerminateExecution(ctx, id, execution.Termination{At: at, Source: "cp", Reason: "cancelled"}, "cancelled"); err != nil {
			t.Fatal(err)
		}
	}
	term("exe-c-old", "2026-01-01T00:00:00.000Z")
	term("exe-c-fresh", "2026-01-03T00:00:00.000Z")
	due, err := s.ListExecutionsPastArtifactRetention(ctx, "2026-01-02T00:00:00.000Z")
	if err != nil || len(due) != 1 || due[0].ID != "exe-c-old" || !due[0].InputPresent {
		t.Fatalf("due=%+v err=%v", due, err)
	}
	// 文件还在时记录不删，避免遗留无记账的孤儿文件。
	if n, err := s.DeleteExecutionsPastRecordRetention(ctx, "2026-01-02T00:00:00.000Z"); err != nil || n != 0 {
		t.Fatalf("deleted %d with files present: %v", n, err)
	}
	if err := s.MarkExecutionFilesRemoved(ctx, "exe-c-old"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.DeleteExecutionsPastRecordRetention(ctx, "2026-01-02T00:00:00.000Z"); err != nil || n != 1 {
		t.Fatalf("deleted %d: %v", n, err)
	}
	if _, err := s.GetExecution(ctx, "c", "exe-c-old"); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("old record: %v", err)
	}
	for _, id := range []string{"exe-c-fresh", "exe-c-running"} {
		if _, err := s.GetExecution(ctx, "c", id); err != nil {
			t.Fatalf("%s must survive: %v", id, err)
		}
	}
	// 记录删除后幂等键失效：同键作为新请求受理。
	again, created, err := s.AcceptExecution(ctx, testExecution("c", "old", "different"), roomy)
	if err != nil || !created || again.RequestHash != "different" {
		t.Fatalf("key after record retention: %+v created=%v err=%v", again, created, err)
	}
}

func TestMarkExecutionRunning(t *testing.T) {
	s := openExecutionStore(t, filepath.Join(t.TempDir(), "a.db"))
	ctx := t.Context()
	if _, _, err := s.AcceptExecution(ctx, testExecution("c", "k", "h"), roomy); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkExecutionRunning(ctx, "exe-c-k"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkExecutionRunning(ctx, "exe-c-k"); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("second: %v", err)
	}
	if err := s.MarkExecutionRunning(ctx, "missing"); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
}

func TestFinalizeUncollectedArtifactsReleasesReservationOnly(t *testing.T) {
	s := openExecutionStore(t, filepath.Join(t.TempDir(), "a.db"))
	ctx := t.Context()
	for _, k := range []string{"stale", "fresh", "running", "collected"} {
		if _, _, err := s.AcceptExecution(ctx, testExecution("c", k, k), roomy); err != nil {
			t.Fatal(err)
		}
	}
	term := func(id, at string) {
		t.Helper()
		if _, _, err := s.TerminateExecution(ctx, id, execution.Termination{At: at, Source: "kubelet", Reason: "exited"}, ""); err != nil {
			t.Fatal(err)
		}
	}
	term("exe-c-stale", "2026-01-01T00:00:00.000Z")
	term("exe-c-fresh", "2026-01-03T00:00:00.000Z")
	term("exe-c-collected", "2026-01-01T00:00:00.000Z")
	if err := s.SetExecutionArtifact(ctx, "exe-c-collected", 300, "sha"); err != nil {
		t.Fatal(err)
	}
	n, err := s.FinalizeUncollectedArtifacts(ctx, "2026-01-02T00:00:00.000Z")
	if err != nil || n != 1 {
		t.Fatalf("finalized %d: %v", n, err)
	}
	reason := func(id string) execution.ArtifactStatus {
		e, err := s.GetExecution(ctx, "c", id)
		if err != nil {
			t.Fatal(err)
		}
		return e.Artifact
	}
	if a := reason("exe-c-stale"); a.State != execution.ArtifactUnavailable || a.Reason != "collection_timeout" {
		t.Fatalf("stale: %+v", a)
	}
	for _, id := range []string{"exe-c-fresh", "exe-c-running"} {
		if a := reason(id); a.Reason != execution.ArtifactNotCollected {
			t.Fatalf("%s: %+v", id, a)
		}
	}
	if a := reason("exe-c-collected"); a.State != execution.ArtifactAvailable {
		t.Fatalf("collected: %+v", a)
	}
	if err := s.SetExecutionArtifact(ctx, "exe-c-stale", 1, "late"); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("late publish after finalize: %v", err)
	}
	// 4 份输入；产物：stale 已释放，collected 记 300，fresh 与 running 仍各留 1000 预留。
	if _, used, _ := s.ExecutionAccounting(ctx); used != 4*testInput+300+2*testReserved {
		t.Fatalf("used=%d", used)
	}
}

func TestExecutionCancelIntentSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "intent.db")
	s := openExecutionStore(t, path)
	ctx := t.Context()
	e, _, err := s.AcceptExecution(ctx, testExecution("bench", "cancel", "h"), roomy)
	if err != nil {
		t.Fatal(err)
	}
	at := execution.FormatTime(time.Now())
	if _, err := s.RequestExecutionCancel(ctx, "other", e.ID, at); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("cross caller: %v", err)
	}
	first, err := s.RequestExecutionCancel(ctx, "bench", e.ID, at)
	if err != nil || first.CancelRequestedAt != at || first.Termination != nil || first.State != execution.ExecutionAccepted {
		t.Fatalf("intent: %+v %v", first, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := reopenExecutionStore(t, path)
	again, err := reopened.RequestExecutionCancel(ctx, "bench", e.ID, execution.FormatTime(time.Now().Add(time.Hour)))
	if err != nil || again.CancelRequestedAt != at || again.Termination != nil {
		t.Fatalf("restarted intent: %+v %v", again, err)
	}
	if active, _, err := reopened.ExecutionAccounting(ctx); err != nil || active != 1 {
		t.Fatalf("intent released active slot: %d %v", active, err)
	}
	exit := 137
	fact := execution.Termination{At: execution.FormatTime(time.Now()), Source: "kubelet", Reason: "oom_killed", ExitCode: &exit, Signal: "9", OOM: true}
	sealed, applied, err := reopened.TerminateExecution(ctx, e.ID, fact, "")
	if err != nil || !applied || sealed.Termination == nil || !reflect.DeepEqual(*sealed.Termination, fact) || sealed.CancelRequestedAt != at {
		t.Fatalf("kubelet fact: %+v %v", sealed, err)
	}
	again, err = reopened.RequestExecutionCancel(ctx, "bench", e.ID, execution.FormatTime(time.Now().Add(2*time.Hour)))
	if err != nil || again.CancelRequestedAt != at || !reflect.DeepEqual(*again.Termination, fact) {
		t.Fatalf("cancel after termination: %+v %v", again, err)
	}
}

func TestExecutionCancelCompletionRace(t *testing.T) {
	s := openExecutionStore(t, filepath.Join(t.TempDir(), "race.db"))
	ctx := t.Context()
	e, _, err := s.AcceptExecution(ctx, testExecution("bench", "race", "h"), roomy)
	if err != nil {
		t.Fatal(err)
	}
	exit := 0
	fact := execution.Termination{At: execution.FormatTime(time.Now()), Source: "kubelet", Reason: "exited", ExitCode: &exit}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err := s.RequestExecutionCancel(ctx, "bench", e.ID, execution.FormatTime(time.Now()))
		errs <- err
	}()
	go func() { defer wg.Done(); _, _, err := s.TerminateExecution(ctx, e.ID, fact, ""); errs <- err }()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.GetExecution(ctx, "bench", e.ID)
	if err != nil || got.Termination == nil || !reflect.DeepEqual(*got.Termination, fact) || got.Artifact.Reason != execution.ArtifactNotCollected {
		t.Fatalf("race rewrote fact: %+v %v", got, err)
	}
}

func TestExecutionRecordRetentionWaitsForResourceCleanup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cleanup.db")
	ctx := t.Context()
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	migrations, err := migrationProvider(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.UpTo(ctx, 49); err != nil {
		t.Fatal(err)
	}
	s := &Store{db: db}
	e, _, err := s.AcceptExecution(ctx, testExecution("bench", "cleanup", "h"), roomy)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.BeginExecutionCreation(ctx, e.ID, "digest", "instance"); err != nil {
		t.Fatal(err)
	}
	old := execution.FormatTime(time.Now().Add(-8 * 24 * time.Hour))
	if _, _, err := s.TerminateExecution(ctx, e.ID, execution.Termination{At: old, Source: "cp", Reason: "pod_lost"}, "pod_lost"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkExecutionFilesRemoved(ctx, e.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = reopenExecutionStore(t, path)
	if work, err := s.ListExecutionWork(ctx); err != nil || len(work) != 1 || work[0].ID != e.ID {
		t.Fatalf("cleanup work lost during upgrade: %+v %v", work, err)
	}
	cutoff := execution.FormatTime(time.Now().Add(-7 * 24 * time.Hour))
	if n, err := s.DeleteExecutionsPastRecordRetention(ctx, cutoff); err != nil || n != 0 {
		t.Fatalf("uncleaned resource lost its record: %d %v", n, err)
	}
	if err := s.SetExecutionResourcesCleaned(ctx, e.ID, true); err != nil {
		t.Fatal(err)
	}
	if work, err := s.ListExecutionWork(ctx); err != nil || len(work) != 0 {
		t.Fatalf("cleaned execution still in work list: %+v %v", work, err)
	}
	if n, err := s.DeleteExecutionsPastRecordRetention(ctx, cutoff); err != nil || n != 1 {
		t.Fatalf("cleaned record did not expire: %d %v", n, err)
	}
}
