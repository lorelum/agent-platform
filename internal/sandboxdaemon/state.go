package sandboxdaemon

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

// Standard POSIX signal exit codes (128 + signal) for unrequested termination.
const (
	ExitCodeSIGINT  = 130
	ExitCodeSIGTERM = 143
)

// ShutdownEvent describes the single irreversible request to terminate the daemon process.
type ShutdownEvent struct {
	Reason    string
	ExitCode  int
	Grace     time.Duration
	StoppedAt time.Time
}

// StateConfig configures the pure in-memory daemon state machine.
type StateConfig struct {
	SandboxID     string
	PodUID        string
	DaemonVersion string
	WorkRoot      string
	DeadlineAt    time.Time
	IdleTimeout   time.Duration
	// Now overrides the clock for deterministic tests; nil uses time.Now (which
	// preserves Go's monotonic reading for jump-proof idle and deadline bounds).
	Now func() time.Time
}

// StateMachine coordinates lifecycle, single-activity mutual exclusion, atomic
// conditional idle fencing, and shutdown triggers strictly in memory under a short mutex.
// Neither I/O nor context cancellation callbacks are executed while holding mu.
type StateMachine struct {
	sandboxID     string
	podUID        string
	daemonVersion string
	workRoot      string
	deadlineAt    time.Time // UTC wall-clock deadline
	deadlineMono  time.Time // monotonic upper bound derived from startup time.Now()
	idleTimeout   time.Duration
	nowFn         func() time.Time

	mu          sync.Mutex
	lifecycle   string
	activeOp    *activeRecord
	idleSince   time.Time // raw nowFn() value (retains monotonic reading in production)
	fencedAt    *time.Time
	fenceReason *string
	shutdown    *ShutdownEvent
	shutdownCh  chan ShutdownEvent
	timerWakeCh chan struct{}
	activeDone  chan struct{}
}

type activeRecord struct {
	kind      string
	id        string
	startedAt time.Time
	cancel    context.CancelFunc
}

// NewStateMachine validates configuration and initializes the state machine in running state.
func NewStateMachine(cfg StateConfig) (*StateMachine, error) {
	if !daemonv1.IsValidSandboxID(cfg.SandboxID) {
		return nil, errors.New("sandboxdaemon: invalid sandboxId")
	}
	if cfg.PodUID == "" {
		return nil, errors.New("sandboxdaemon: podUid is required")
	}
	if cfg.DeadlineAt.IsZero() {
		return nil, errors.New("sandboxdaemon: deadlineAt is required")
	}
	minIdle := time.Duration(daemonv1.MinIdleTimeoutSeconds) * time.Second
	maxIdle := time.Duration(daemonv1.MaxIdleTimeoutSeconds) * time.Second
	if cfg.IdleTimeout < minIdle || cfg.IdleTimeout > maxIdle {
		return nil, errors.New("sandboxdaemon: idleTimeout out of range")
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn() // keep monotonic reading when using time.Now
	deadlineAt := cfg.DeadlineAt.UTC()
	remain := deadlineAt.Sub(now)
	if remain <= 0 {
		return nil, errors.New("sandboxdaemon: deadlineAt is already in the past")
	}

	version := cfg.DaemonVersion
	if version == "" {
		version = "0.1.0"
	}
	workRoot := cfg.WorkRoot
	if workRoot == "" {
		workRoot = daemonv1.MountWorkRoot
	}
	return &StateMachine{
		sandboxID:     cfg.SandboxID,
		podUID:        cfg.PodUID,
		daemonVersion: version,
		workRoot:      workRoot,
		deadlineAt:    deadlineAt,
		deadlineMono:  now.Add(remain),
		idleTimeout:   cfg.IdleTimeout,
		nowFn:         nowFn,
		lifecycle:     daemonv1.LifecycleRunning,
		idleSince:     now,
		shutdownCh:    make(chan ShutdownEvent, 1),
		timerWakeCh:   make(chan struct{}, 1),
	}, nil
}

// withLock runs fn under s.mu with a single clock reading and invokes any returned
// cancel callback strictly AFTER releasing s.mu.
func (s *StateMachine) withLock(fn func(now time.Time) context.CancelFunc) {
	s.mu.Lock()
	cancel := fn(s.nowFn())
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// deadlineRemainingLocked enforces both wall-clock deadlineAt (catches forward jumps)
// and monotonic deadlineMono (prevents backward clock jumps from extending lifetime).
func (s *StateMachine) deadlineRemainingLocked(now time.Time) time.Duration {
	wallRem := s.deadlineAt.Sub(now)
	monoRem := s.deadlineMono.Sub(now)
	if monoRem < wallRem {
		return monoRem
	}
	return wallRem
}

func (s *StateMachine) notifyTimerLocked() {
	select {
	case s.timerWakeCh <- struct{}{}:
	default:
	}
}

// ShutdownChan emits at most one authoritative ShutdownEvent when stop or deadline triggers.
func (s *StateMachine) ShutdownChan() <-chan ShutdownEvent { return s.shutdownCh }

// TimerWakeChan notifies the event-driven timer loop when idle/deadline schedule changes.
func (s *StateMachine) TimerWakeChan() <-chan struct{} { return s.timerWakeCh }

// NextTimerDelay returns the exact delay until the next local deadline or idle transition.
func (s *StateMachine) NextTimerDelay() (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shutdown != nil {
		return 0, false
	}
	now := s.nowFn()
	d := s.deadlineRemainingLocked(now)
	if s.lifecycle == daemonv1.LifecycleRunning && s.activeOp == nil {
		idleRem := s.idleTimeout - now.Sub(s.idleSince)
		if idleRem < d {
			d = idleRem
		}
	}
	if d < 0 {
		d = 0
	}
	return d, true
}

// WaitActiveDone waits until any active operation releases its slot or ctx expires.
func (s *StateMachine) WaitActiveDone(ctx context.Context) bool {
	s.mu.Lock()
	ch := s.activeDone
	s.mu.Unlock()
	if ch == nil {
		return true
	}
	select {
	case <-ch:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *StateMachine) activeOpWireLocked() *daemonv1.ActiveOp {
	if s.activeOp == nil {
		return nil
	}
	return &daemonv1.ActiveOp{
		Kind:      s.activeOp.kind,
		ID:        s.activeOp.id,
		StartedAt: daemonv1.FormatTimestamp(s.activeOp.startedAt),
	}
}

// beginShutdownLocked applies the single irreversible terminal shutdown transition.
// It checks s.shutdown FIRST so a subsequent stop/deadline/signal never overwrites the
// initial lifecycle, fenceReason, fencedAt, stopReason, stoppedAt, or exitCode.
// When preserveFencedAt is true (e.g., idle_fenced -> explicit Stop), existing fencedAt
// is preserved while StoppedAt records the new stop timestamp. Because idle_fenced does
// not set s.shutdown, reaching deadlineAt while idle_fenced still overrides fencedAt and
// transitions cleanly to deadline_expired.
func (s *StateMachine) beginShutdownLocked(now time.Time, nextLifecycle, fenceReason, stopReason string, exitCode int, grace time.Duration, preserveFencedAt bool) context.CancelFunc {
	if s.shutdown != nil {
		return nil
	}
	t := now
	r := fenceReason
	s.lifecycle = nextLifecycle
	if !preserveFencedAt || s.fencedAt == nil {
		s.fencedAt = &t
	}
	s.fenceReason = &r
	ev := ShutdownEvent{
		Reason:    stopReason,
		ExitCode:  exitCode,
		Grace:     grace,
		StoppedAt: t,
	}
	s.shutdown = &ev
	select {
	case s.shutdownCh <- ev:
	default:
	}
	s.notifyTimerLocked()
	if s.activeOp != nil {
		return s.activeOp.cancel
	}
	return nil
}

func (s *StateMachine) checkDeadlineLocked(now time.Time) context.CancelFunc {
	if s.shutdown != nil || s.deadlineRemainingLocked(now) > 0 {
		return nil
	}
	return s.beginShutdownLocked(
		now,
		daemonv1.LifecycleDeadlineExpired,
		daemonv1.FenceReasonDeadlineExceeded,
		daemonv1.StopReasonDeadlineExceeded,
		daemonv1.ExitCodeDeadlineExceeded,
		time.Duration(daemonv1.DefaultGraceSeconds)*time.Second,
		false,
	)
}

func (s *StateMachine) lifecycleRejectionLocked() (*daemonv1.ErrorResponse, int) {
	switch s.lifecycle {
	case daemonv1.LifecycleIdleFenced:
		return &daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeIdleFenced,
			Message: "sandbox is fenced for idle reclaim",
			Details: map[string]any{
				"fencedAt":    daemonv1.FormatTimestamp(*s.fencedAt),
				"fenceReason": *s.fenceReason,
			},
		}, http.StatusConflict
	case daemonv1.LifecycleStopping:
		return &daemonv1.ErrorResponse{Code: daemonv1.ErrCodeStopping, Message: "sandbox is stopping"}, http.StatusConflict
	case daemonv1.LifecycleUnhealthy:
		return &daemonv1.ErrorResponse{Code: daemonv1.ErrCodeDaemonUnhealthy, Message: "sandbox daemon is unhealthy"}, http.StatusInternalServerError
	default:
		return &daemonv1.ErrorResponse{Code: daemonv1.ErrCodeDeadlineExpired, Message: "sandbox deadline has expired"}, http.StatusConflict
	}
}

func (s *StateMachine) busyErrorLocked() *daemonv1.ErrorResponse {
	return &daemonv1.ErrorResponse{
		Code:    daemonv1.ErrCodeBusy,
		Message: "another operation is currently active",
		Details: map[string]any{
			"activeOp":  s.activeOpWireLocked(),
			"idleSince": daemonv1.FormatTimestamp(s.idleSince),
		},
	}
}

// Status returns an atomic read-only snapshot. Never resets idleSince.
func (s *StateMachine) Status() daemonv1.StatusResponse {
	var resp daemonv1.StatusResponse
	s.withLock(func(now time.Time) context.CancelFunc {
		cancel := s.checkDeadlineLocked(now)
		var fencedAtStr, fenceReasonStr *string
		if s.fencedAt != nil {
			v := daemonv1.FormatTimestamp(*s.fencedAt)
			fencedAtStr = &v
		}
		if s.fenceReason != nil {
			v := *s.fenceReason
			fenceReasonStr = &v
		}
		resp = daemonv1.StatusResponse{
			Lifecycle:   s.lifecycle,
			ActiveOp:    s.activeOpWireLocked(),
			IdleSince:   daemonv1.FormatTimestamp(s.idleSince),
			FencedAt:    fencedAtStr,
			FenceReason: fenceReasonStr,
			DeadlineAt:  daemonv1.FormatTimestamp(s.deadlineAt),
			ServerTime:  daemonv1.FormatTimestamp(now),
		}
		return cancel
	})
	return resp
}

// ReadySnapshot returns GET /v1/ready when lifecycle == running, else 409. Never resets idleSince.
func (s *StateMachine) ReadySnapshot() (daemonv1.ReadyResponse, *daemonv1.ErrorResponse, int) {
	var resp daemonv1.ReadyResponse
	var errResp *daemonv1.ErrorResponse
	code := http.StatusOK
	s.withLock(func(now time.Time) context.CancelFunc {
		cancel := s.checkDeadlineLocked(now)
		if s.lifecycle != daemonv1.LifecycleRunning {
			errResp, code = s.lifecycleRejectionLocked()
			return cancel
		}
		resp = daemonv1.ReadyResponse{
			ProtocolVersion:      daemonv1.ProtocolVersion,
			SandboxID:            s.sandboxID,
			PodUID:               s.podUID,
			DaemonVersion:        s.daemonVersion,
			Lifecycle:            s.lifecycle,
			DeadlineAt:           daemonv1.FormatTimestamp(s.deadlineAt),
			IdleTimeoutSeconds:   int(s.idleTimeout / time.Second),
			IdleSince:            daemonv1.FormatTimestamp(s.idleSince),
			ServerTime:           daemonv1.FormatTimestamp(now),
			WorkRoot:             s.workRoot,
			WorkspacePreexisting: false,
			ActiveOp:             s.activeOpWireLocked(),
		}
		return cancel
	})
	return resp, errResp, code
}

// TryAcquireActivity atomically claims the single active operation slot in memory.
func (s *StateMachine) TryAcquireActivity(parent context.Context, kind, id string) (context.Context, func(), *daemonv1.ErrorResponse, int) {
	if parent == nil {
		parent = context.Background()
	}
	var (
		opCtx   context.Context
		release func()
		errResp *daemonv1.ErrorResponse
		code    = http.StatusOK
	)
	s.withLock(func(now time.Time) context.CancelFunc {
		cancelPending := s.checkDeadlineLocked(now)
		if s.lifecycle != daemonv1.LifecycleRunning {
			errResp, code = s.lifecycleRejectionLocked()
			return cancelPending
		}
		if s.activeOp != nil {
			errResp, code = s.busyErrorLocked(), http.StatusConflict
			return nil
		}
		var cancel context.CancelFunc
		opCtx, cancel = context.WithCancel(parent)
		doneCh := make(chan struct{})
		rec := &activeRecord{kind: kind, id: id, startedAt: now, cancel: cancel}
		s.activeOp = rec
		s.activeDone = doneCh
		s.notifyTimerLocked()

		var once sync.Once
		release = func() {
			once.Do(func() {
				cancel()
				s.withLock(func(relNow time.Time) context.CancelFunc {
					if s.activeOp == rec {
						s.activeOp = nil
						s.idleSince = relNow
						close(doneCh)
						s.activeDone = nil
						s.notifyTimerLocked()
					}
					return nil
				})
			})
		}
		return nil
	})
	return opCtx, release, errResp, code
}

func (s *StateMachine) tryIdleFenceLocked(now time.Time) (daemonv1.IdleFenceResponse, *daemonv1.ErrorResponse, int) {
	if s.lifecycle != daemonv1.LifecycleRunning {
		return daemonv1.IdleFenceResponse{
			Fenced:    true,
			Reason:    *s.fenceReason,
			FencedAt:  daemonv1.FormatTimestamp(*s.fencedAt),
			IdleSince: daemonv1.FormatTimestamp(s.idleSince),
		}, nil, http.StatusOK
	}
	if s.activeOp != nil {
		return daemonv1.IdleFenceResponse{}, s.busyErrorLocked(), http.StatusConflict
	}
	elapsed := now.Sub(s.idleSince)
	if elapsed < s.idleTimeout {
		remMs := (s.idleTimeout - elapsed).Milliseconds()
		if remMs < 1 {
			remMs = 1
		}
		return daemonv1.IdleFenceResponse{}, &daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeNotIdle,
			Message: "idle timeout has not elapsed",
			Details: map[string]any{
				"idleSince":       daemonv1.FormatTimestamp(s.idleSince),
				"idleRemainingMs": remMs,
			},
		}, http.StatusConflict
	}
	t := now
	reason := daemonv1.FenceReasonIdleTimeout
	s.lifecycle = daemonv1.LifecycleIdleFenced
	s.fencedAt = &t
	s.fenceReason = &reason
	s.notifyTimerLocked()
	return daemonv1.IdleFenceResponse{
		Fenced:    true,
		Reason:    reason,
		FencedAt:  daemonv1.FormatTimestamp(t),
		IdleSince: daemonv1.FormatTimestamp(s.idleSince),
	}, nil, http.StatusOK
}

// IdleFence runs the atomic conditional idle-fence rule shared by HTTP idle-fence
// and the local daemon timer. Entering idle_fenced keeps the daemon alive and queryable.
func (s *StateMachine) IdleFence() (daemonv1.IdleFenceResponse, *daemonv1.ErrorResponse, int) {
	var resp daemonv1.IdleFenceResponse
	var errResp *daemonv1.ErrorResponse
	code := http.StatusOK
	s.withLock(func(now time.Time) context.CancelFunc {
		cancel := s.checkDeadlineLocked(now)
		resp, errResp, code = s.tryIdleFenceLocked(now)
		return cancel
	})
	return resp, errResp, code
}

// Stop handles POST /v1/lifecycle/stop.
func (s *StateMachine) Stop(reason string, grace time.Duration) (daemonv1.StopResponse, *daemonv1.ErrorResponse, int) {
	if !daemonv1.IsValidStopReason(reason) {
		return daemonv1.StopResponse{}, &daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "unsupported stop reason",
		}, http.StatusBadRequest
	}
	var resp daemonv1.StopResponse
	var errResp *daemonv1.ErrorResponse
	code := http.StatusOK
	s.withLock(func(now time.Time) context.CancelFunc {
		cancel := s.checkDeadlineLocked(now)
		alreadyReclaiming := s.shutdown != nil && s.shutdown.Reason == daemonv1.StopReasonReclaimIdleFenced
		if reason == daemonv1.StopReasonReclaimIdleFenced && s.lifecycle != daemonv1.LifecycleIdleFenced && !alreadyReclaiming {
			errResp = &daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeNotIdleFenced,
				Message: "sandbox is not in idle_fenced state",
				Details: map[string]any{"lifecycle": s.lifecycle},
			}
			code = http.StatusConflict
			return cancel
		}
		// Never fabricate a successful HTTP stop receipt after an unrequested signal
		// already transitioned the daemon to unhealthy.
		if s.lifecycle == daemonv1.LifecycleUnhealthy {
			errResp, code = s.lifecycleRejectionLocked()
			return cancel
		}
		if s.shutdown == nil {
			wasIdleFenced := s.lifecycle == daemonv1.LifecycleIdleFenced
			fenceReason := daemonv1.FenceReasonExplicitStop
			if wasIdleFenced {
				fenceReason = daemonv1.FenceReasonIdleTimeout
			}
			cancel = s.beginShutdownLocked(now, daemonv1.LifecycleStopping, fenceReason, reason, daemonv1.ExitCodeGracefulStop, grace, wasIdleFenced)
		}
		resp = daemonv1.StopResponse{
			Accepted:  true,
			Lifecycle: s.lifecycle,
			Reason:    s.shutdown.Reason,
			StoppedAt: daemonv1.FormatTimestamp(s.shutdown.StoppedAt),
		}
		return cancel
	})
	return resp, errResp, code
}

// TriggerSignalTerminate handles an unrequested OS termination signal (SIGTERM -> 143,
// SIGINT -> 130) using existing unhealthy/daemon_unhealthy semantics without spoofing
// an HTTP stop reason or exit code 0. Earlier HTTP stop (0) or deadline (124) wins.
func (s *StateMachine) TriggerSignalTerminate(exitCode int) {
	s.withLock(func(now time.Time) context.CancelFunc {
		if cancel := s.checkDeadlineLocked(now); cancel != nil {
			return cancel
		}
		return s.beginShutdownLocked(
			now,
			daemonv1.LifecycleUnhealthy,
			daemonv1.FenceReasonDaemonUnhealthy,
			"",
			exitCode,
			time.Duration(daemonv1.DefaultGraceSeconds)*time.Second,
			false,
		)
	})
}

// CheckLocalTimers evaluates deadlineAt (exit 124) and local idle fence (stays alive) atomically.
func (s *StateMachine) CheckLocalTimers() {
	s.withLock(func(now time.Time) context.CancelFunc {
		if cancel := s.checkDeadlineLocked(now); cancel != nil {
			return cancel
		}
		if s.shutdown == nil && s.lifecycle == daemonv1.LifecycleRunning && s.activeOp == nil && now.Sub(s.idleSince) >= s.idleTimeout {
			_, _, _ = s.tryIdleFenceLocked(now)
		}
		return nil
	})
}
