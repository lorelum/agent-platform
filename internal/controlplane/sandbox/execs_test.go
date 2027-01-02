package sandbox_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite/sqlitetest"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

func boolPtr(b bool) *bool { return &b }

type failExecStore struct {
	*sqlite.Store
	failApplyOne   atomic.Bool
	failApplyBatch atomic.Bool
}

func (s *failExecStore) ApplyObservedExecState(ctx context.Context, sandboxID, execID string, state daemonv1.ExecState, clearFence bool, now time.Time) (sandbox.ExecRecord, bool, error) {
	if s.failApplyOne.Swap(false) {
		return sandbox.ExecRecord{}, false, errors.New("injected sqlite exec apply error")
	}
	return s.Store.ApplyObservedExecState(ctx, sandboxID, execID, state, clearFence, now)
}

func (s *failExecStore) ApplyObservedExecStatesBatch(ctx context.Context, sandboxID string, states []daemonv1.ExecState, clearFence bool, now time.Time) (int, error) {
	if s.failApplyBatch.Swap(false) {
		return 0, errors.New("injected sqlite exec batch apply error")
	}
	return s.Store.ApplyObservedExecStatesBatch(ctx, sandboxID, states, clearFence, now)
}

func TestSandboxLongExecAdmissionAndReplay(t *testing.T) {
	ctx := t.Context()
	clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	store, _ := sqlitetest.New(t)
	rt := newFakeRuntime(clock)
	wide := newTestService(t, store, rt, clock, func(o *testOptions) {
		o.TimeLimits = sandbox.TimeLimits{MaxTTLSeconds: 28800, MaxExecTimeoutSeconds: 25200}
	})
	const caller = "caller-a"
	caps, err := wide.Capabilities(ctx, caller)
	if err != nil || caps.Limits.TTLSeconds.Max != 28800 || caps.Limits.ExecTimeoutSeconds.Max != 25200 || caps.Limits.ExecTimeoutSeconds.Default != 300 {
		t.Fatalf("capabilities: %+v %v", caps, err)
	}
	legacy := createReadySandbox(t, wide, caller, "legacy")
	if legacy.ExecMaxTimeoutSeconds == nil || *legacy.ExecMaxTimeoutSeconds != 3600 {
		t.Fatal(legacy.ExecMaxTimeoutSeconds)
	}
	var invalid *sandbox.ValidationError
	calls := 0
	rt.onSubmitExec = func(_ context.Context, _, _ string, r daemonv1.ExecRequest, _ *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error, bool) {
		calls++
		if r.EffectiveDeadlineAt != "2026-12-24T20:00:00Z" {
			t.Errorf("expected hard deadline, got %s", r.EffectiveDeadlineAt)
		}
		return daemonv1.ExecState{ExecID: r.ExecID, OpKey: r.OpKey, RequestFingerprint: r.RequestFingerprint, Status: daemonv1.ExecStatusRunning, Source: daemonv1.SourceSandbox}, http.StatusAccepted, nil, true
	}
	reject := func(s *sandbox.Service, id string, timeout int) {
		t.Helper()
		req := sandbox.ExecRequest{Argv: []string{"true"}, TimeoutSeconds: intPtr(timeout)}
		if _, _, err := s.SubmitExec(ctx, caller, id, "rejected", req); !errors.As(err, &invalid) {
			t.Fatalf("timeout %d: %v", timeout, err)
		}
		if _, err := s.GetExecByKey(ctx, caller, id, "rejected"); !errors.Is(err, sandbox.ErrNotFound) {
			t.Fatalf("consumed rejected key: %v", err)
		}
	}
	reject(wide, legacy.ID, 3601)
	rt.onVerifyReady = func(_ context.Context, exp sandbox.ReadyExpectation) (daemonv1.ReadyResponse, error, bool) {
		return daemonv1.ReadyResponse{PodUID: exp.PodUID, ExecMaxTimeoutSeconds: 25200}, nil, true
	}
	create := sandbox.CreateRequest{Template: "ubuntu-node-offline", TTLSeconds: intPtr(28800)}
	tooLong := create
	tooLong.TTLSeconds = intPtr(28801)
	if _, _, err := wide.Create(ctx, caller, "long", tooLong); !errors.As(err, &invalid) {
		t.Fatal(err)
	}
	sb, created, err := wide.Create(ctx, caller, "long", create)
	if err != nil || !created {
		t.Fatalf("create: %v %v", created, err)
	}
	// Before Ready the stored daemon limit is only a placeholder, not an admission decision.
	checkNotReady := func() {
		t.Helper()
		v, err := wide.Get(ctx, caller, sb.ID)
		if err != nil || v.ExecMaxTimeoutSeconds != nil {
			t.Fatalf("unnegotiated exec limit: %+v, %v", v, err)
		}
		req := sandbox.ExecRequest{Argv: []string{"true"}, TimeoutSeconds: intPtr(7200)}
		if _, _, err := wide.SubmitExec(ctx, caller, sb.ID, "run", req); !errors.Is(err, sandbox.ErrInvalidState) {
			t.Errorf("new long exec before ready: %v, want ErrInvalidState", err)
		}
	}
	checkNotReady()
	reject(wide, sb.ID, 25201)
	if claimed, err := store.ClaimNextQueuedSandbox(ctx, clock.Now(), 4, func(sandbox.CallerPolicy, string) sandbox.DequeueDecision {
		return sandbox.DequeueDecision{Authorized: true, MaxActive: 2}
	}); err != nil || !claimed {
		t.Fatalf("claim queued sandbox: %v, %v", claimed, err)
	}
	checkNotReady()
	stepAndWait(ctx, wide, 6)
	sb, err = wide.Get(ctx, caller, sb.ID)
	if err != nil || sb.State != sandbox.StateReady || sb.ExecMaxTimeoutSeconds == nil || *sb.ExecMaxTimeoutSeconds != 25200 {
		t.Fatalf("ready: %+v %v", sb, err)
	}
	reject(wide, sb.ID, 25201)
	clock.Advance(2 * time.Hour)
	req := sandbox.ExecRequest{Argv: []string{"true"}, TimeoutSeconds: intPtr(25200)}
	ex, created, err := wide.SubmitExec(ctx, caller, sb.ID, "run", req)
	if err != nil || !created || ex.TimeoutSeconds != 25200 {
		t.Fatalf("submit: %+v %v", ex, err)
	}
	narrow := newTestService(t, store, rt, clock, nil)
	replay, created, err := narrow.Create(ctx, caller, "long", create)
	if err != nil || created || replay.ID != sb.ID || replay.ExecMaxTimeoutSeconds == nil || *replay.ExecMaxTimeoutSeconds != 3600 || replay.DeadlineAt == nil || *replay.DeadlineAt != *sb.DeadlineAt {
		t.Fatalf("create replay: %+v %v", replay, err)
	}
	create.TTLSeconds = intPtr(7201)
	if _, _, err := narrow.Create(ctx, caller, "long", create); !errors.Is(err, sandbox.ErrIdempotencyConflict) {
		t.Fatal(err)
	}
	if _, _, err := narrow.Create(ctx, caller, "new", create); !errors.As(err, &invalid) {
		t.Fatal(err)
	}
	got, created, err := narrow.SubmitExec(ctx, caller, sb.ID, "run", req)
	if err != nil || created || got.ExecID != ex.ExecID || got.TimeoutSeconds != 25200 {
		t.Fatalf("exec replay: %+v %v", got, err)
	}
	req.TimeoutSeconds = intPtr(3601)
	if _, _, err := narrow.SubmitExec(ctx, caller, sb.ID, "run", req); !errors.Is(err, sandbox.ErrIdempotencyConflict) {
		t.Fatal(err)
	}
	reject(narrow, sb.ID, 3601)
	if calls != 1 {
		t.Fatalf("dispatched %d times", calls)
	}
}

func TestSandboxKillAfterLostReceipt(t *testing.T) {
	for _, tc := range []struct {
		name           string
		before, during time.Duration
	}{
		{"confirmed in window", 0, 0},
		{"expired before kill", 30 * time.Second, 0},
		{"expired during kill", 29 * time.Second, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
			store, _ := sqlitetest.New(t)
			rt := newFakeRuntime(clock)
			svc := newTestService(t, store, rt, clock, nil)
			sb := createReadySandbox(t, svc, "caller-a", "kill-after-loss")
			req := sandbox.ExecRequest{Argv: []string{"true"}}
			rt.onSubmitExec = func(_ context.Context, _, _ string, r daemonv1.ExecRequest, _ *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error, bool) {
				if r.OpKey == "lost" {
					return daemonv1.ExecState{}, 0, sandbox.ErrRuntimeDaemonUnreachable, true
				}
				return daemonv1.ExecState{ExecID: r.ExecID, OpKey: r.OpKey, RequestFingerprint: r.RequestFingerprint, Status: daemonv1.ExecStatusRunning, Source: daemonv1.SourceSandbox}, http.StatusAccepted, nil, true
			}
			if _, _, err := svc.SubmitExec(ctx, "caller-a", sb.ID, "lost", req); !errors.Is(err, sandbox.ErrOperationUnknown) {
				t.Fatal(err)
			}
			v, err := svc.GetExecByKey(ctx, "caller-a", sb.ID, "lost")
			if err != nil {
				t.Fatal(err)
			}
			page, err := svc.ListExecs(ctx, "caller-a", sb.ID, 20, "")
			if err != nil || len(page.Items) != 1 || page.Items[0].Status != sandbox.ExecStatusUnknown || page.Items[0].ExecID != v.ExecID {
				t.Fatalf("lost receipt history: %+v %v", page, err)
			}
			if _, _, err := svc.DownloadFile(ctx, "caller-a", sb.ID, "path=outputs/answer", time.Second); !errors.Is(err, sandbox.ErrWriteFenced) {
				t.Fatalf("file read bypassed unknown dispatch fence: %v", err)
			}
			rt.onKillExec = func(_ context.Context, _, _, id string, _ int) (daemonv1.ExecState, int, error, bool) {
				if tc.before >= 30*time.Second {
					t.Fatal("expired dispatch reached daemon")
				}
				clock.Advance(tc.during)
				reason := daemonv1.TerminatedByCallerKill
				return daemonv1.ExecState{ExecID: id, OpKey: v.OpKey, RequestFingerprint: v.RequestFingerprint, Status: daemonv1.ExecStatusCancelled, TerminatedBy: &reason, ReapClean: boolPtr(true), Source: daemonv1.SourceSandbox}, http.StatusOK, nil, true
			}
			clock.Advance(tc.before)
			_, code, err := svc.KillExec(ctx, "caller-a", sb.ID, v.ExecID, 1)
			if tc.before+tc.during >= 30*time.Second {
				if !errors.Is(err, sandbox.ErrInvalidState) {
					t.Fatalf("late kill: %v", err)
				}
				stepAndWait(ctx, svc, 2)
				end, e := svc.Get(ctx, "caller-a", sb.ID)
				if e != nil || end.TerminationReason == nil || *end.TerminationReason != sandbox.ReasonWriteFenceTimeout {
					t.Fatalf("expired kill prevented recovery: %+v %v", end, e)
				}
				return
			}
			if err != nil || code != http.StatusOK {
				t.Fatalf("kill: %d %v", code, err)
			}
			if _, created, e := svc.SubmitExec(ctx, "caller-a", sb.ID, "next", req); e != nil || !created {
				t.Fatalf("next dispatch blocked: %v", e)
			}
		})
	}
}

// Group 2: Concurrent same-key side-effect=1, same-key conflict (input & injectGateway),
// lost receipt -> unknown + writeFenced (blocks writes, allows DELETE), CP restart before
// and after dispatch, generic 404 vs EXEC_NOT_FOUND + fence-absent, late 202 vs fast-exit,
// UID replacement -> lost, and 30s write_fence_timeout obeying earlier sandbox.deadlineAt.
func TestSandboxExecGroup2IdempotencyRecoveryFenceAndLost(t *testing.T) {
	ctx := context.Background()

	t.Run("concurrent_same_key_runs_once_and_conflicts_on_change", func(t *testing.T) {
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		store, _ := sqlitetest.New(t)
		rt := newFakeRuntime(clock)
		svc := newTestService(t, store, rt, clock, nil)
		sb := createReadySandbox(t, svc, "caller-a", "ck-exec-conc")

		var sideEffects atomic.Int32
		gate := make(chan struct{})
		rt.onSubmitExec = func(_ context.Context, _, _ string, req daemonv1.ExecRequest, _ *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error, bool) {
			sideEffects.Add(1)
			<-gate
			started := daemonv1.FormatTimestamp(clock.Now())
			return daemonv1.ExecState{
				ExecID: req.ExecID, OpKey: req.OpKey, RequestFingerprint: req.RequestFingerprint,
				Status: daemonv1.ExecStatusRunning, Source: daemonv1.SourceSandbox, StartedAt: &started,
			}, http.StatusAccepted, nil, true
		}

		req := sandbox.ExecRequest{Argv: []string{"echo", "hi"}, StdinBase64: "aGVsbG8="}
		var wg sync.WaitGroup
		results := make([]sandbox.ExecView, 2)
		created := make([]bool, 2)
		errs := make([]error, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				results[idx], created[idx], errs[idx] = svc.SubmitExec(ctx, "caller-a", sb.ID, "op-conc", req)
			}(i)
		}
		// Wait briefly for first goroutine to reach daemon submit and second to hit replay.
		time.Sleep(40 * time.Millisecond)
		close(gate)
		wg.Wait()

		if sideEffects.Load() != 1 {
			t.Fatalf("expected exactly 1 daemon SubmitExec side effect, got %d", sideEffects.Load())
		}
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("unexpected concurrent errors: %v, %v", errs[0], errs[1])
		}
		if results[0].ExecID != results[1].ExecID || created[0] == created[1] {
			t.Fatalf("expected one 202 and one 200 replay with same execId: res=%+v created=%v", results, created)
		}

		// Same key changing argv or toggling injectGateway=true -> ErrIdempotencyConflict.
		if _, _, err := svc.SubmitExec(ctx, "caller-a", sb.ID, "op-conc", sandbox.ExecRequest{Argv: []string{"echo", "changed"}}); !errors.Is(err, sandbox.ErrIdempotencyConflict) {
			t.Fatalf("expected ErrIdempotencyConflict on argv change, got %v", err)
		}
		if _, _, err := svc.SubmitExec(ctx, "caller-a", sb.ID, "op-conc", sandbox.ExecRequest{Argv: []string{"echo", "hi"}, StdinBase64: "aGVsbG8=", InjectGateway: boolPtr(true)}); !errors.Is(err, sandbox.ErrIdempotencyConflict) {
			t.Fatalf("expected ErrIdempotencyConflict on injectGateway toggle, got %v", err)
		}
	})

	t.Run("lost_receipt_fence_and_background_recovery_without_replaying_stdin", func(t *testing.T) {
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		store, _ := sqlitetest.New(t)
		rt := newFakeRuntime(clock)
		svc := newTestService(t, store, rt, clock, nil)
		sb := createReadySandbox(t, svc, "caller-a", "ck-exec-lost-rcpt")

		var submittedReq daemonv1.ExecRequest
		rt.onSubmitExec = func(_ context.Context, _, _ string, req daemonv1.ExecRequest, _ *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error, bool) {
			submittedReq = req
			// Daemon actually accepted, but HTTP response lost (disconnect).
			return daemonv1.ExecState{}, 0, sandbox.ErrRuntimeDaemonUnreachable, true
		}

		_, _, err := svc.SubmitExec(ctx, "caller-a", sb.ID, "op-lost", sandbox.ExecRequest{
			Argv: []string{"cat"}, StdinBase64: "b25lLXNob3Qtc3RkaW4=",
		})
		if !errors.Is(err, sandbox.ErrOperationUnknown) {
			t.Fatalf("expected ErrOperationUnknown on lost receipt, got %v", err)
		}

		// Sandbox is writeFenced; new write is blocked, GET by opKey recovers execId & unknown status.
		sbView, _ := svc.Get(ctx, "caller-a", sb.ID)
		if !sbView.WriteFenced {
			t.Fatal("sandbox must be writeFenced after unknown exec")
		}
		if _, _, err := svc.SubmitExec(ctx, "caller-a", sb.ID, "op-blocked", sandbox.ExecRequest{Argv: []string{"true"}}); !errors.Is(err, sandbox.ErrWriteFenced) {
			t.Fatalf("expected ErrWriteFenced for new exec while fenced, got %v", err)
		}
		keyView, err := svc.GetExecByKey(ctx, "caller-a", sb.ID, "op-lost")
		if err != nil || keyView.ExecID != submittedReq.ExecID || keyView.Status != sandbox.ExecStatusUnknown {
			t.Fatalf("GetExecByKey = %+v err=%v", keyView, err)
		}

		// Background reconciler discovers daemon already ran & succeeded -> syncs & clears fence!
		exitZero := 0
		clean := true
		started := daemonv1.FormatTimestamp(clock.Now())
		finished := daemonv1.FormatTimestamp(clock.Now().Add(2 * time.Second))
		rt.onGetExec = func(_ context.Context, _, _, execID string, _ int, _ bool) (daemonv1.ExecState, error, bool) {
			if execID != submittedReq.ExecID {
				return daemonv1.ExecState{}, sandbox.ErrRuntimeDaemonUnreachable, true
			}
			return daemonv1.ExecState{
				ExecID: execID, OpKey: "op-lost", RequestFingerprint: submittedReq.RequestFingerprint,
				Status: daemonv1.ExecStatusSucceeded, Source: daemonv1.SourceSandbox,
				ExitCode: &exitZero, StdoutBytes: 42, StdoutRetainedBytes: 42,
				ReapClean: &clean, StartedAt: &started, FinishedAt: &finished,
			}, nil, true
		}

		clock.Advance(2 * time.Second)
		svc.Step(ctx)
		svc.WaitIdle()

		recovered, err := svc.GetExecByKey(ctx, "caller-a", sb.ID, "op-lost")
		if err != nil || recovered.Status != sandbox.ExecStatusSucceeded || recovered.ExitCode == nil || *recovered.ExitCode != 0 || recovered.StdoutBytes != 42 {
			t.Fatalf("expected recovered succeeded exec, got %+v err=%v", recovered, err)
		}
		sbCleared, _ := svc.Get(ctx, "caller-a", sb.ID)
		if sbCleared.WriteFenced {
			t.Fatal("writeFenced should clear after background exec convergence")
		}
	})

	t.Run("restart_before_dispatch_generic_404_ignored_then_fence_absent_confirms_not_started", func(t *testing.T) {
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		store, _ := sqlitetest.New(t)
		rt := newFakeRuntime(clock)
		svc := newTestService(t, store, rt, clock, nil)
		sb := createReadySandbox(t, svc, "caller-a", "ck-exec-pre-crash")

		// Simulate CP crash after BeginSandboxExec (status=starting, dispatch_confirmed=0) before daemon call.
		const crashExecID = "33333333-3333-4333-8333-333333333701"
		if _, err := store.BeginSandboxExec(ctx, sandbox.BeginExecParams{
			CallerID: "caller-a", SandboxID: sb.ID, OpKey: "op-pre-crash", ExecID: crashExecID,
			Argv: []string{"true"}, StdinSHA256: daemonv1.EmptyBytesSHA256, TimeoutSeconds: 60, Now: clock.Now(),
		}); err != nil {
			t.Fatal(err)
		}

		// CP restarts and runs RecoverOnStartup before opening HTTP.
		svc2 := newTestService(t, store, rt, clock, nil)
		n, err := svc2.RecoverOnStartup(ctx)
		if err != nil || n != 1 {
			t.Fatalf("RecoverOnStartup = %d err=%v", n, err)
		}

		// Generic 404 NOT_FOUND (pre-A5 daemon) MUST NOT trigger fence-absent or not_started!
		fenceCalls := 0
		rt.onGetExec = func(_ context.Context, _, _, _ string, _ int, _ bool) (daemonv1.ExecState, error, bool) {
			return daemonv1.ExecState{}, &sandbox.DaemonAPIError{
				StatusCode: http.StatusNotFound,
				Body:       daemonv1.ErrorResponse{Code: daemonv1.ErrCodeNotFound, Message: "endpoint not found"},
			}, true
		}
		rt.onFenceExecAbsent = func(_ context.Context, _, _, _ string, _ bool) (daemonv1.ExecFenceAbsentResponse, error, bool) {
			fenceCalls++
			return daemonv1.ExecFenceAbsentResponse{Existed: false, Fenced: true}, nil, true
		}
		svc2.Step(ctx)
		svc2.WaitIdle()
		if fenceCalls != 0 {
			t.Fatalf("generic 404 NOT_FOUND must NOT call fence-absent, got %d calls", fenceCalls)
		}
		stillUnknown, _ := svc2.GetExecByKey(ctx, "caller-a", sb.ID, "op-pre-crash")
		if stillUnknown.Status != sandbox.ExecStatusUnknown {
			t.Fatalf("expected unknown after generic 404, got %+v", stillUnknown)
		}

		// Exact 404 EXEC_NOT_FOUND triggers atomic fence-absent -> not_started & clears fence!
		rt.onGetExec = func(_ context.Context, _, _, _ string, _ int, _ bool) (daemonv1.ExecState, error, bool) {
			return daemonv1.ExecState{}, &sandbox.DaemonAPIError{
				StatusCode: http.StatusNotFound,
				Body:       daemonv1.ErrorResponse{Code: daemonv1.ErrCodeExecNotFound, Message: "exec not found"},
			}, true
		}
		clock.Advance(2 * time.Second)
		svc2.Step(ctx)
		svc2.WaitIdle()
		if fenceCalls != 1 {
			t.Fatalf("expected 1 fence-absent call on EXEC_NOT_FOUND, got %d", fenceCalls)
		}
		notStarted, _ := svc2.GetExecByKey(ctx, "caller-a", sb.ID, "op-pre-crash")
		sbClean, _ := svc2.Get(ctx, "caller-a", sb.ID)
		if notStarted.Status != sandbox.ExecStatusNotStarted || sbClean.WriteFenced {
			t.Fatalf("expected not_started & unfenced, got exec=%+v sb=%+v", notStarted, sbClean)
		}
	})

	t.Run("write_fence_timeout_30s_preserves_unknown_and_uid_replace_marks_lost", func(t *testing.T) {
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		store, _ := sqlitetest.New(t)
		rt := newFakeRuntime(clock)
		svc := newTestService(t, store, rt, clock, nil)
		sb1 := createReadySandbox(t, svc, "caller-a", "ck-exec-wft")
		sb2 := createReadySandbox(t, svc, "caller-a", "ck-exec-uidrep")

		// sb1: daemon unreachable for 30s -> write_fence_timeout, exec stays unknown!
		rt.onSubmitExec = func(_ context.Context, _, _ string, _ daemonv1.ExecRequest, _ *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error, bool) {
			return daemonv1.ExecState{}, 0, sandbox.ErrRuntimeDaemonTimeout, true
		}
		if _, _, err := svc.SubmitExec(ctx, "caller-a", sb1.ID, "op-wft", sandbox.ExecRequest{Argv: []string{"true"}}); !errors.Is(err, sandbox.ErrOperationUnknownTimeout) {
			t.Fatalf("expected ErrOperationUnknownTimeout, got %v", err)
		}
		clock.Advance(31 * time.Second)
		svc.Step(ctx)
		svc.WaitIdle()
		svc.Step(ctx)
		svc.WaitIdle()

		sb1Done, _ := svc.Get(ctx, "caller-a", sb1.ID)
		ex1Done, _ := svc.GetExecByKey(ctx, "caller-a", sb1.ID, "op-wft")
		if sb1Done.State != sandbox.StateTerminated || sb1Done.TerminationReason == nil || *sb1Done.TerminationReason != sandbox.ReasonWriteFenceTimeout {
			t.Fatalf("expected terminated(write_fence_timeout), got %+v", sb1Done)
		}
		if ex1Done.Status != sandbox.ExecStatusUnknown {
			t.Fatalf("expected write_fence_timeout exec to stay unknown (distinct from lost), got %+v", ex1Done)
		}

		// sb2: Pod UID replaced while exec unknown -> exec becomes lost, sandbox pod_lost, NEVER replayed!
		if _, _, err := svc.SubmitExec(ctx, "caller-a", sb2.ID, "op-uidrep", sandbox.ExecRequest{Argv: []string{"true"}}); !errors.Is(err, sandbox.ErrOperationUnknownTimeout) {
			t.Fatalf("expected ErrOperationUnknownTimeout, got %v", err)
		}
		rt.mu.Lock()
		p := rt.pods[sb2.ID]
		p.UID = "substitute-pod-uid-999"
		rt.pods[sb2.ID] = p
		rt.mu.Unlock()

		clock.Advance(2 * time.Second)
		svc.Step(ctx)
		svc.WaitIdle()
		svc.Step(ctx)
		svc.WaitIdle()

		sb2Done, _ := svc.Get(ctx, "caller-a", sb2.ID)
		ex2Done, _ := svc.GetExecByKey(ctx, "caller-a", sb2.ID, "op-uidrep")
		if sb2Done.State != sandbox.StateTerminated || sb2Done.TerminationReason == nil || *sb2Done.TerminationReason != sandbox.ReasonPodLost {
			t.Fatalf("expected terminated(pod_lost) on UID replacement, got %+v", sb2Done)
		}
		if ex2Done.Status != sandbox.ExecStatusLost {
			t.Fatalf("expected lost on Pod UID replacement, got %+v", ex2Done)
		}
	})
}

// Group 4: Zero GET /execs/{execId} calls after two rounds (succeeded + failed),
// then verify (a) idle_timeout, (b) explicit DELETE, (c) CP restart + immediate DELETE
// all preserve BOTH rounds' factual results before StopDaemon/DeletePod; also verify
// temporary unreachable != lost, known terminal preserved on pod loss, and logs 410.
func TestSandboxExecGroup4UnpolledBackgroundAndPreDeleteSync(t *testing.T) {
	ctx := context.Background()

	runScenario := func(t *testing.T, mode string) {
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		store, _ := sqlitetest.New(t)
		rt := newFakeRuntime(clock)
		svc := newTestService(t, store, rt, clock, nil)
		sb := createReadySandbox(t, svc, "caller-a", "ck-unpolled-"+mode)

		var (
			mu         sync.Mutex
			daemonExec = make(map[string]daemonv1.ExecState)
			stopped    bool
		)

		rt.onSubmitExec = func(_ context.Context, _, _ string, req daemonv1.ExecRequest, _ *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error, bool) {
			started := daemonv1.FormatTimestamp(clock.Now())
			finished := daemonv1.FormatTimestamp(clock.Now().Add(time.Second))
			clean := true
			// Daemon immediately returns running on POST, while in daemon memory it finishes.
			exitVal := 0
			finalStatus := daemonv1.ExecStatusSucceeded
			var outBytes, errBytes int64 = 120, 0
			if req.OpKey == "round-2" {
				exitVal = 42
				finalStatus = daemonv1.ExecStatusFailed
				outBytes, errBytes = 10, 77
			}
			mu.Lock()
			daemonExec[req.ExecID] = daemonv1.ExecState{
				ExecID: req.ExecID, OpKey: req.OpKey, RequestFingerprint: req.RequestFingerprint,
				Status: finalStatus, Source: daemonv1.SourceSandbox, ExitCode: &exitVal,
				StdoutBytes: outBytes, StdoutRetainedBytes: outBytes,
				StderrBytes: errBytes, StderrRetainedBytes: errBytes,
				ReapClean: &clean, StartedAt: &started, FinishedAt: &finished,
			}
			mu.Unlock()
			return daemonv1.ExecState{
				ExecID: req.ExecID, OpKey: req.OpKey, RequestFingerprint: req.RequestFingerprint,
				Status: daemonv1.ExecStatusRunning, Source: daemonv1.SourceSandbox, StartedAt: &started,
			}, http.StatusAccepted, nil, true
		}

		rt.onListExecs = func(_ context.Context, _, _ string, _ bool) ([]daemonv1.ExecState, error, bool) {
			mu.Lock()
			defer mu.Unlock()
			if stopped {
				return nil, sandbox.ErrRuntimeDaemonUnreachable, true
			}
			items := make([]daemonv1.ExecState, 0, len(daemonExec))
			for _, st := range daemonExec {
				items = append(items, st)
			}
			return items, nil, true
		}
		rt.onGetExec = func(_ context.Context, _, _, execID string, _ int, _ bool) (daemonv1.ExecState, error, bool) {
			mu.Lock()
			defer mu.Unlock()
			if stopped {
				return daemonv1.ExecState{}, sandbox.ErrRuntimeDaemonUnreachable, true
			}
			st, ok := daemonExec[execID]
			if !ok {
				return daemonv1.ExecState{}, &sandbox.DaemonAPIError{StatusCode: 404, Body: daemonv1.ErrorResponse{Code: daemonv1.ErrCodeExecNotFound}}, true
			}
			return st, nil, true
		}
		rt.onStopDaemon = func(_ context.Context, _, _ string, req daemonv1.StopRequest) (daemonv1.StopResponse, error, bool) {
			mu.Lock()
			stopped = true
			mu.Unlock()
			return daemonv1.StopResponse{Accepted: true, Lifecycle: daemonv1.LifecycleStopping, Reason: req.Reason, StoppedAt: daemonv1.FormatTimestamp(clock.Now())}, nil, true
		}

		// Submit TWO rounds and NEVER call GET /execs/{execId}!
		r1, c1, err := svc.SubmitExec(ctx, "caller-a", sb.ID, "round-1", sandbox.ExecRequest{Argv: []string{"echo", "ok"}})
		if err != nil || !c1 || r1.Status != sandbox.ExecStatusRunning {
			t.Fatalf("round-1 submit = %+v created=%v err=%v", r1, c1, err)
		}
		r2, c2, err := svc.SubmitExec(ctx, "caller-a", sb.ID, "round-2", sandbox.ExecRequest{Argv: []string{"sh", "-c", "exit 42"}})
		if err != nil || !c2 || r2.Status != sandbox.ExecStatusRunning {
			t.Fatalf("round-2 submit = %+v created=%v err=%v", r2, c2, err)
		}

		// Both rounds have the same timestamp. A history read must neither
		// probe the already-finished daemon records nor change the deadline.
		first, err := svc.ListExecs(ctx, "caller-a", sb.ID, 1, "")
		if err != nil || len(first.Items) != 1 || first.NextCursor == nil || first.Items[0].ExecID != max(r1.ExecID, r2.ExecID) || first.Items[0].Status != sandbox.ExecStatusRunning || !first.Items[0].ContentAvailable || first.Items[0].WaitTimedOut {
			t.Fatalf("running history: %+v %v", first, err)
		}
		second, err := svc.ListExecs(ctx, "caller-a", sb.ID, 1, *first.NextCursor)
		if err != nil || len(second.Items) != 1 || second.NextCursor != nil || second.Items[0].ExecID != min(r1.ExecID, r2.ExecID) {
			t.Fatalf("second page: %+v %v", second, err)
		}
		if after, err := svc.Get(ctx, "caller-a", sb.ID); err != nil || after.DeadlineAt == nil || *after.DeadlineAt != *sb.DeadlineAt {
			t.Fatalf("history changed deadline: %+v %v", after, err)
		}

		activeSvc := svc
		switch mode {
		case "idle":
			rt.onDaemonStatus = func(_ context.Context, _, _ string) (daemonv1.StatusResponse, error, bool) {
				return daemonv1.StatusResponse{
					Lifecycle:  daemonv1.LifecycleRunning,
					IdleSince:  daemonv1.FormatTimestamp(clock.Now().Add(-10 * time.Minute)),
					DeadlineAt: daemonv1.FormatTimestamp(clock.Now().Add(20 * time.Minute)),
					ServerTime: daemonv1.FormatTimestamp(clock.Now()),
				}, nil, true
			}
			clock.Advance(6 * time.Minute)
			activeSvc.Step(ctx)
			activeSvc.WaitIdle()
		case "delete":
			if _, status, err := activeSvc.Delete(ctx, "caller-a", sb.ID); err != nil || status != http.StatusAccepted {
				t.Fatalf("DELETE = %d err=%v", status, err)
			}
		case "restart_delete":
			svc2 := newTestService(t, store, rt, clock, nil)
			if n, err := svc2.RecoverOnStartup(ctx); err != nil || n != 0 {
				t.Fatalf("confirmed running execs must NOT be recovered as unknown: n=%d err=%v", n, err)
			}
			activeSvc = svc2
			if _, status, err := activeSvc.Delete(ctx, "caller-a", sb.ID); err != nil || status != http.StatusAccepted {
				t.Fatalf("DELETE after restart = %d err=%v", status, err)
			}
		}

		// Reconcile terminating -> pre-delete probe saves BOTH rounds BEFORE StopDaemon -> terminated.
		for i := 0; i < 4; i++ {
			activeSvc.Step(ctx)
			activeSvc.WaitIdle()
		}

		sbTerm, _ := activeSvc.Get(ctx, "caller-a", sb.ID)
		if sbTerm.State != sandbox.StateTerminated {
			t.Fatalf("[%s] expected terminated, got %+v", mode, sbTerm)
		}
		v1, err := activeSvc.GetExecByKey(ctx, "caller-a", sb.ID, "round-1")
		if err != nil || v1.Status != sandbox.ExecStatusSucceeded || v1.ExitCode == nil || *v1.ExitCode != 0 || v1.StdoutBytes != 120 || v1.ContentAvailable {
			t.Fatalf("[%s] round-1 factual result lost: %+v err=%v", mode, v1, err)
		}
		v2, err := activeSvc.GetExecByKey(ctx, "caller-a", sb.ID, "round-2")
		if err != nil || v2.Status != sandbox.ExecStatusFailed || v2.ExitCode == nil || *v2.ExitCode != 42 || v2.StderrBytes != 77 || v2.ContentAvailable {
			t.Fatalf("[%s] round-2 factual result lost: %+v err=%v", mode, v2, err)
		}
		retained, err := activeSvc.ListExecs(ctx, "caller-a", sb.ID, 20, "")
		if err != nil || len(retained.Items) != 2 || retained.Items[0].ContentAvailable || retained.Items[1].ContentAvailable || retained.Items[0].ExecID != first.Items[0].ExecID || retained.Items[0].Status == retained.Items[1].Status {
			t.Fatalf("retained history with stopped daemon: %+v %v", retained, err)
		}
		// Logs unavailable (410) after termination.
		if _, err := activeSvc.ReadExecLogs(ctx, "caller-a", sb.ID, r1.ExecID, daemonv1.LogStreamStdout, 0, 1024); !errors.Is(err, sandbox.ErrContentUnavailable) {
			t.Fatalf("[%s] expected ErrContentUnavailable for logs after termination, got %v", mode, err)
		}
	}

	t.Run("idle_reclaim", func(t *testing.T) { runScenario(t, "idle") })
	t.Run("explicit_delete", func(t *testing.T) { runScenario(t, "delete") })
	t.Run("restart_then_immediate_delete", func(t *testing.T) { runScenario(t, "restart_delete") })

	t.Run("unreachable_not_lost_vs_pod_gone_marks_running_lost_keeps_known_terminal", func(t *testing.T) {
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		store, _ := sqlitetest.New(t)
		rt := newFakeRuntime(clock)
		svc := newTestService(t, store, rt, clock, nil)
		sb := createReadySandbox(t, svc, "caller-a", "ck-unreach-vs-lost")

		rt.onSubmitExec = func(_ context.Context, _, _ string, req daemonv1.ExecRequest, _ *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error, bool) {
			started := daemonv1.FormatTimestamp(clock.Now())
			if req.OpKey == "done-before-loss" {
				z := 0
				cl := true
				return daemonv1.ExecState{
					ExecID: req.ExecID, OpKey: req.OpKey, RequestFingerprint: req.RequestFingerprint,
					Status: daemonv1.ExecStatusSucceeded, Source: daemonv1.SourceSandbox,
					ExitCode: &z, ReapClean: &cl, StartedAt: &started, FinishedAt: &started,
				}, http.StatusAccepted, nil, true
			}
			return daemonv1.ExecState{
				ExecID: req.ExecID, OpKey: req.OpKey, RequestFingerprint: req.RequestFingerprint,
				Status: daemonv1.ExecStatusRunning, Source: daemonv1.SourceSandbox, StartedAt: &started,
			}, http.StatusAccepted, nil, true
		}

		_, _, _ = svc.SubmitExec(ctx, "caller-a", sb.ID, "done-before-loss", sandbox.ExecRequest{Argv: []string{"true"}})
		runExec, _, _ := svc.SubmitExec(ctx, "caller-a", sb.ID, "running-at-loss", sandbox.ExecRequest{Argv: []string{"sleep", "60"}})

		// Daemon temporarily unreachable while Pod is Running -> GetExec returns 503 ErrUnavailable
		// (NEVER swallows RPC failure or fakes waitTimedOut), while DB stays running (NOT lost!).
		rt.onDaemonStatus = func(_ context.Context, _, _ string) (daemonv1.StatusResponse, error, bool) {
			return daemonv1.StatusResponse{}, sandbox.ErrRuntimeDaemonUnreachable, true
		}
		rt.onGetExec = func(_ context.Context, _, _, _ string, _ int, _ bool) (daemonv1.ExecState, error, bool) {
			return daemonv1.ExecState{}, sandbox.ErrRuntimeDaemonUnreachable, true
		}
		var probes atomic.Int32
		rt.onGetPod = func(context.Context, string, bool) (sandbox.ObservedPod, error, bool) {
			probes.Add(1)
			return sandbox.ObservedPod{}, nil, false
		}
		clock.Advance(4 * time.Second)
		stepAndWait(ctx, svc, 4)
		if probes.Load() != 0 {
			t.Fatal("confirmed exec bypassed ready throttle")
		}
		clock.Advance(time.Second)
		stepAndWait(ctx, svc, 1)
		if probes.Load() != 1 {
			t.Fatal("ready poll did not refresh exec after interval")
		}
		if _, err := svc.GetExec(ctx, "caller-a", sb.ID, runExec.ExecID, 0); !errors.Is(err, sandbox.ErrUnavailable) {
			t.Fatalf("expected ErrUnavailable when daemon unreachable, got %v", err)
		}
		// Timeout on GetExec RPC must return ErrOperationUnknownTimeout (NEVER fake waitTimedOut=true).
		rt.onGetExec = func(_ context.Context, _, _, _ string, _ int, _ bool) (daemonv1.ExecState, error, bool) {
			return daemonv1.ExecState{}, sandbox.ErrRuntimeDaemonTimeout, true
		}
		if _, err := svc.GetExec(ctx, "caller-a", sb.ID, runExec.ExecID, 5000); !errors.Is(err, sandbox.ErrOperationUnknownTimeout) {
			t.Fatalf("expected ErrOperationUnknownTimeout on RPC timeout, got %v", err)
		}
		// Stored status via GetExecByKey remains running (NOT lost!).
		vRun, _ := svc.GetExecByKey(ctx, "caller-a", sb.ID, "running-at-loss")
		if vRun.Status != sandbox.ExecStatusRunning {
			t.Fatalf("transient daemon unreachable must NOT mark exec lost, got %+v", vRun)
		}

		// Now K8s confirms original Pod disappeared -> running becomes lost, succeeded stays succeeded!
		rt.mu.Lock()
		delete(rt.pods, sb.ID)
		rt.mu.Unlock()
		clock.Advance(5 * time.Second)
		svc.Step(ctx)
		svc.WaitIdle()
		svc.Step(ctx)
		svc.WaitIdle()

		vLost, _ := svc.GetExecByKey(ctx, "caller-a", sb.ID, "running-at-loss")
		vDone, _ := svc.GetExecByKey(ctx, "caller-a", sb.ID, "done-before-loss")
		if vLost.Status != sandbox.ExecStatusLost {
			t.Fatalf("expected running exec to become lost on pod disappearance, got %+v", vLost)
		}
		if vDone.Status != sandbox.ExecStatusSucceeded {
			t.Fatalf("already-known terminal exec must NOT be overwritten to lost, got %+v", vDone)
		}
	})
}

// Group 5: Replay same-key same-param (200) and diff-param (409) across all four
// conditions (starting, unknown, writeFenced, terminated) with zero extra daemon calls;
// template update does not mutate existing sandbox frozen defaultWorkdir/TemplateEnv.
func TestSandboxExecGroup5ReplayAcrossFourStatesAndFrozenTemplate(t *testing.T) {
	ctx := context.Background()
	clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	store, _ := sqlitetest.New(t)
	rt := newFakeRuntime(clock)
	svc := newTestService(t, store, rt, clock, nil)
	sb := createReadySandbox(t, svc, "caller-a", "ck-exec-g5")

	var submitCalls atomic.Int32
	rt.onSubmitExec = func(_ context.Context, _, _ string, req daemonv1.ExecRequest, _ *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error, bool) {
		submitCalls.Add(1)
		z := 0
		cl := true
		ts := daemonv1.FormatTimestamp(clock.Now())
		return daemonv1.ExecState{
			ExecID: req.ExecID, OpKey: req.OpKey, RequestFingerprint: req.RequestFingerprint,
			Status: daemonv1.ExecStatusSucceeded, Source: daemonv1.SourceSandbox,
			ExitCode: &z, ReapClean: &cl, StartedAt: &ts, FinishedAt: &ts,
		}, http.StatusAccepted, nil, true
	}

	reqBase := sandbox.ExecRequest{Argv: []string{"echo", "base"}}
	reqDiff := sandbox.ExecRequest{Argv: []string{"echo", "base"}, InjectGateway: boolPtr(true)}

	// 1. Replay while status=starting (unconfirmed placeholder).
	const idStart = "33333333-3333-4333-8333-333333333801"
	if _, err := store.BeginSandboxExec(ctx, sandbox.BeginExecParams{
		CallerID: "caller-a", SandboxID: sb.ID, OpKey: "k-start", ExecID: idStart,
		Argv: reqBase.Argv, StdinSHA256: daemonv1.EmptyBytesSHA256, TimeoutSeconds: 300, Now: clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	v, created, err := svc.SubmitExec(ctx, "caller-a", sb.ID, "k-start", reqBase)
	if err != nil || created || v.ExecID != idStart || v.Status != sandbox.ExecStatusStarting {
		t.Fatalf("starting replay failed: v=%+v created=%v err=%v", v, created, err)
	}
	if _, _, err := svc.SubmitExec(ctx, "caller-a", sb.ID, "k-start", reqDiff); !errors.Is(err, sandbox.ErrIdempotencyConflict) {
		t.Fatalf("starting diff-param expected conflict, got %v", err)
	}

	// 2. Replay while status=unknown AND sandbox writeFenced=true.
	if applied, err := store.MarkExecUnknownAndFence(ctx, sb.ID, idStart, clock.Now()); err != nil || !applied {
		t.Fatalf("MarkExecUnknownAndFence failed: applied=%v err=%v", applied, err)
	}
	v, created, err = svc.SubmitExec(ctx, "caller-a", sb.ID, "k-start", reqBase)
	if err != nil || created || v.ExecID != idStart || v.Status != sandbox.ExecStatusUnknown {
		t.Fatalf("unknown/fenced replay failed: v=%+v created=%v err=%v", v, created, err)
	}
	if _, _, err := svc.SubmitExec(ctx, "caller-a", sb.ID, "k-start", reqDiff); !errors.Is(err, sandbox.ErrIdempotencyConflict) {
		t.Fatalf("unknown/fenced diff-param expected conflict, got %v", err)
	}

	// Clear fence via MarkExecNotStarted, submit a normal succeeded exec "k-term", then re-fence via another key.
	_, _, _ = store.MarkExecNotStarted(ctx, sb.ID, idStart, "", true, clock.Now())
	vTerm, created, err := svc.SubmitExec(ctx, "caller-a", sb.ID, "k-term", reqBase)
	if err != nil || !created || submitCalls.Load() != 1 {
		t.Fatalf("submit k-term failed: v=%+v created=%v calls=%d err=%v", vTerm, created, submitCalls.Load(), err)
	}

	// 3. Replay k-term while sandbox is writeFenced by a DIFFERENT unknown op.
	const idFenceOther = "33333333-3333-4333-8333-333333333802"
	_, _ = store.BeginSandboxExec(ctx, sandbox.BeginExecParams{
		CallerID: "caller-a", SandboxID: sb.ID, OpKey: "k-other", ExecID: idFenceOther,
		Argv: []string{"true"}, StdinSHA256: daemonv1.EmptyBytesSHA256, TimeoutSeconds: 60, Now: clock.Now(),
	})
	_, _ = store.MarkExecUnknownAndFence(ctx, sb.ID, idFenceOther, clock.Now())
	v, created, err = svc.SubmitExec(ctx, "caller-a", sb.ID, "k-term", reqBase)
	if err != nil || created || v.ExecID != vTerm.ExecID || v.Status != sandbox.ExecStatusSucceeded {
		t.Fatalf("writeFenced replay of k-term failed: v=%+v created=%v err=%v", v, created, err)
	}
	if _, _, err := svc.SubmitExec(ctx, "caller-a", sb.ID, "k-term", reqDiff); !errors.Is(err, sandbox.ErrIdempotencyConflict) {
		t.Fatalf("writeFenced diff-param expected conflict, got %v", err)
	}

	// 4. Replay k-term after sandbox is terminated AND after CP restarts with a CHANGED template defaultWorkdir!
	_, _, _ = svc.Delete(ctx, "caller-a", sb.ID)
	for i := 0; i < 4; i++ {
		svc.Step(ctx)
		svc.WaitIdle()
	}
	svcUpdatedTmpl := newTestService(t, store, rt, clock, func(o *testOptions) {
		o.Templates[0].DefaultWorkdir = "/work/workspace/v2-changed"
		o.Templates[0].DefaultEnv = map[string]string{"NEW_KEY": "v2"}
	})
	v, created, err = svcUpdatedTmpl.SubmitExec(ctx, "caller-a", sb.ID, "k-term", reqBase)
	if err != nil || created || v.ExecID != vTerm.ExecID || v.Status != sandbox.ExecStatusSucceeded || v.ContentAvailable {
		t.Fatalf("terminated replay after template update failed: v=%+v created=%v err=%v", v, created, err)
	}
	if _, _, err := svcUpdatedTmpl.SubmitExec(ctx, "caller-a", sb.ID, "k-term", reqDiff); !errors.Is(err, sandbox.ErrIdempotencyConflict) {
		t.Fatalf("terminated diff-param expected conflict, got %v", err)
	}
	if submitCalls.Load() != 1 {
		t.Fatalf("replays MUST NOT invoke daemon again; submitCalls=%d", submitCalls.Load())
	}
}

// Regression tests for parent review items 1, 2, 3, and 5:
// - 65 rapid unpolled rounds + immediate DELETE synced via ONE batch ListExecs RPC (zero lost!)
// - Transient SQLite batch error delays Pod deletion until retry persists facts
// - Triple identity mismatch (wrong opKey/fingerprint) rejected on GET/Kill/Submit
// - GetExec/KillExec DB errors are NOT swallowed or replaced with stale/synthesized views
// - Sub-second RFC3339Nano EffectiveDeadlineAt preserves full 1s timeout near second boundary
// - Omitted cwd == explicit defaultWorkdir produces identical fingerprint and 200 replay.
func TestSandboxExecReviewRegressionsBatchSyncTripleIdentityAndPrecision(t *testing.T) {
	ctx := context.Background()

	t.Run("65_rapid_unpolled_rounds_immediate_delete_and_db_retry", func(t *testing.T) {
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
		baseStore, _ := sqlitetest.New(t)
		store := &failExecStore{Store: baseStore}
		rt := newFakeRuntime(clock)
		setCallers(t, store, []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 2, MaxQueued: 4}})
		setAssets(t, store, []sandbox.TemplateSpec{defaultTemplate()})
		svc, err := sandbox.New(store, rt, sandbox.Options{
			GlobalMaxActive: 4, GlobalMaxQueued: 8,
			Now: clock.Now,
		})
		if err != nil {
			t.Fatal(err)
		}
		sb := createReadySandbox(t, svc, "caller-a", "ck-rapid-65")

		var (
			mu          sync.Mutex
			daemonExecs = make(map[string]daemonv1.ExecState, 65)
			listCalls   atomic.Int32
			stopped     atomic.Bool
		)
		rt.onSubmitExec = func(_ context.Context, _, _ string, req daemonv1.ExecRequest, _ *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error, bool) {
			started := daemonv1.FormatTimestamp(clock.Now())
			finished := daemonv1.FormatTimestamp(clock.Now().Add(time.Second))
			clean := true
			exitVal := 0
			st := daemonv1.ExecStatusSucceeded
			if req.OpKey == "rapid-64" {
				exitVal = 9
				st = daemonv1.ExecStatusFailed
			}
			mu.Lock()
			daemonExecs[req.ExecID] = daemonv1.ExecState{
				ExecID: req.ExecID, OpKey: req.OpKey, RequestFingerprint: req.RequestFingerprint,
				Status: st, Source: daemonv1.SourceSandbox, ExitCode: &exitVal,
				StdoutBytes: 10, StdoutRetainedBytes: 10, ReapClean: &clean,
				StartedAt: &started, FinishedAt: &finished,
			}
			mu.Unlock()
			return daemonv1.ExecState{
				ExecID: req.ExecID, OpKey: req.OpKey, RequestFingerprint: req.RequestFingerprint,
				Status: daemonv1.ExecStatusRunning, Source: daemonv1.SourceSandbox, StartedAt: &started,
			}, http.StatusAccepted, nil, true
		}
		rt.onListExecs = func(_ context.Context, _, _ string, _ bool) ([]daemonv1.ExecState, error, bool) {
			listCalls.Add(1)
			if stopped.Load() {
				return nil, sandbox.ErrRuntimeDaemonUnreachable, true
			}
			mu.Lock()
			defer mu.Unlock()
			out := make([]daemonv1.ExecState, 0, len(daemonExecs))
			for _, v := range daemonExecs {
				out = append(out, v)
			}
			return out, nil, true
		}
		rt.onStopDaemon = func(_ context.Context, _, _ string, req daemonv1.StopRequest) (daemonv1.StopResponse, error, bool) {
			stopped.Store(true)
			return daemonv1.StopResponse{Accepted: true, Lifecycle: daemonv1.LifecycleStopping, Reason: req.Reason, StoppedAt: daemonv1.FormatTimestamp(clock.Now())}, nil, true
		}

		const totalRounds = 65
		for i := 0; i < totalRounds; i++ {
			if _, created, err := svc.SubmitExec(ctx, "caller-a", sb.ID, fmt.Sprintf("rapid-%d", i), sandbox.ExecRequest{Argv: []string{"true"}}); err != nil || !created {
				t.Fatalf("submit round %d failed: created=%v err=%v", i, created, err)
			}
		}

		// Inject a one-shot SQLite batch persist error before immediate DELETE:
		// cleanup MUST NOT stop/delete Pod on the failed DB tick; next tick retries & saves all 65!
		store.failApplyBatch.Store(true)
		if _, status, err := svc.Delete(ctx, "caller-a", sb.ID); err != nil || status != http.StatusAccepted {
			t.Fatalf("DELETE failed: %d err=%v", status, err)
		}
		svc.Step(ctx)
		svc.WaitIdle()
		if stopped.Load() || rt.podDeletes > 0 {
			t.Fatal("Pod MUST NOT be stopped or deleted when batch DB persist of observed execs failed")
		}

		// Next ticks succeed: persist all 65 rounds, stop daemon, delete Pod, terminate.
		for i := 0; i < 4; i++ {
			svc.Step(ctx)
			svc.WaitIdle()
		}
		sbDone, _ := svc.Get(ctx, "caller-a", sb.ID)
		if sbDone.State != sandbox.StateTerminated {
			t.Fatalf("expected terminated after retry, got %+v", sbDone)
		}
		for i := 0; i < totalRounds; i++ {
			v, err := svc.GetExecByKey(ctx, "caller-a", sb.ID, fmt.Sprintf("rapid-%d", i))
			wantStatus := sandbox.ExecStatusSucceeded
			wantExit := 0
			if i == 64 {
				wantStatus = sandbox.ExecStatusFailed
				wantExit = 9
			}
			if err != nil || v.Status != wantStatus || v.ExitCode == nil || *v.ExitCode != wantExit {
				t.Fatalf("round %d lost or mismatched after 65-round immediate delete: %+v err=%v", i, v, err)
			}
		}
		if listCalls.Load() > 3 {
			t.Fatalf("expected O(1) batch ListExecs calls (<=3 including retry), got %d", listCalls.Load())
		}
	})

	t.Run("triple_identity_mismatch_db_error_no_swallow_subsecond_deadline_and_default_cwd_fp", func(t *testing.T) {
		// Clock at .950s near second boundary to prove 1s timeout is NOT truncated to 50ms.
		clock := newFakeClock(time.Date(2026, 12, 24, 12, 0, 0, 950_000_000, time.UTC))
		baseStore, _ := sqlitetest.New(t)
		store := &failExecStore{Store: baseStore}
		rt := newFakeRuntime(clock)
		setCallers(t, store, []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 2, MaxQueued: 4}})
		setAssets(t, store, []sandbox.TemplateSpec{defaultTemplate()})
		svc, err := sandbox.New(store, rt, sandbox.Options{
			GlobalMaxActive: 4, GlobalMaxQueued: 8,
			Now: clock.Now,
		})
		if err != nil {
			t.Fatal(err)
		}
		sb := createReadySandbox(t, svc, "caller-a", "ck-triple-prec")

		var gotEffDeadline time.Time
		rt.onSubmitExec = func(_ context.Context, _, _ string, req daemonv1.ExecRequest, _ *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error, bool) {
			parsed, pErr := time.Parse(time.RFC3339Nano, req.EffectiveDeadlineAt)
			if pErr != nil {
				t.Errorf("EffectiveDeadlineAt not RFC3339Nano: %q", req.EffectiveDeadlineAt)
			}
			gotEffDeadline = parsed
			started := daemonv1.FormatTimestamp(clock.Now())
			return daemonv1.ExecState{
				ExecID: req.ExecID, OpKey: req.OpKey, RequestFingerprint: req.RequestFingerprint,
				Status: daemonv1.ExecStatusRunning, Source: daemonv1.SourceSandbox, StartedAt: &started,
			}, http.StatusAccepted, nil, true
		}

		// Submit with omitted cwd and timeoutSeconds=1 at .950s.
		v1, created, err := svc.SubmitExec(ctx, "caller-a", sb.ID, "op-prec", sandbox.ExecRequest{
			Argv: []string{"sleep", "5"}, TimeoutSeconds: intPtr(1),
		})
		if err != nil || !created {
			t.Fatalf("submit failed: %+v err=%v", v1, err)
		}
		if diff := gotEffDeadline.Sub(clock.Now()); diff < 900*time.Millisecond {
			t.Fatalf("EffectiveDeadlineAt truncated: remaining=%v want ~1s", diff)
		}

		// Replay with explicit default cwd "/work/workspace" MUST match omitted-cwd fingerprint -> 200!
		vRep, repCreated, err := svc.SubmitExec(ctx, "caller-a", sb.ID, "op-prec", sandbox.ExecRequest{
			Argv: []string{"sleep", "5"}, Cwd: strPtr("/work/workspace"), TimeoutSeconds: intPtr(1),
		})
		if err != nil || repCreated || vRep.ExecID != v1.ExecID {
			t.Fatalf("explicit default cwd must match omitted cwd fingerprint: v=%+v created=%v err=%v", vRep, repCreated, err)
		}

		// Triple identity mismatch on GetExec (wrong requestFingerprint) -> ErrUnavailable (NOT 200).
		rt.onGetExec = func(_ context.Context, _, _, execID string, _ int, _ bool) (daemonv1.ExecState, error, bool) {
			ts := daemonv1.FormatTimestamp(clock.Now())
			z := 0
			cl := true
			return daemonv1.ExecState{
				ExecID: execID, OpKey: "op-prec",
				RequestFingerprint: "sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
				Status:             daemonv1.ExecStatusSucceeded, Source: daemonv1.SourceSandbox,
				ExitCode: &z, ReapClean: &cl, StartedAt: &ts, FinishedAt: &ts,
			}, nil, true
		}
		if _, err := svc.GetExec(ctx, "caller-a", sb.ID, v1.ExecID, 0); !errors.Is(err, sandbox.ErrUnavailable) {
			t.Fatalf("expected ErrUnavailable on GetExec fingerprint mismatch, got %v", err)
		}

		// DB persist failure on GetExec & KillExec MUST return error (never swallow or return stale 200!).
		goodDone := func() daemonv1.ExecState {
			ts := daemonv1.FormatTimestamp(clock.Now())
			z := 0
			cl := true
			return daemonv1.ExecState{
				ExecID: v1.ExecID, OpKey: "op-prec", RequestFingerprint: v1.RequestFingerprint,
				Status: daemonv1.ExecStatusSucceeded, Source: daemonv1.SourceSandbox,
				ExitCode: &z, ReapClean: &cl, StartedAt: &ts, FinishedAt: &ts,
			}
		}
		rt.onGetExec = func(_ context.Context, _, _, _ string, _ int, _ bool) (daemonv1.ExecState, error, bool) {
			return goodDone(), nil, true
		}
		store.failApplyOne.Store(true)
		if _, err := svc.GetExec(ctx, "caller-a", sb.ID, v1.ExecID, 0); err == nil {
			t.Fatal("GetExec MUST NOT swallow SQLite persist error")
		}

		rt.onKillExec = func(_ context.Context, _, _, _ string, _ int) (daemonv1.ExecState, int, error, bool) {
			return goodDone(), http.StatusOK, nil, true
		}
		store.failApplyOne.Store(true)
		if _, _, err := svc.KillExec(ctx, "caller-a", sb.ID, v1.ExecID, 1); err == nil {
			t.Fatal("KillExec MUST NOT swallow SQLite persist error and return stale 200")
		}
	})
}
