package sandboxdaemon

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

// ShutdownEvent describes an authoritative request to terminate the daemon process.
type ShutdownEvent struct {
	Reason   string
	ExitCode int
	Grace    time.Duration
}

// StateConfig configures the pure in-memory daemon state machine.
type StateConfig struct {
	SandboxID     string
	PodUID        string
	DaemonVersion string
	WorkRoot      string
	DeadlineAt    time.Time
	IdleTimeout   time.Duration
	// Now overrides wall/monotonic clock for deterministic tests; nil uses real clocks
	// (pure monotonic elapsed for idle, wall + monotonic cap for deadlineAt).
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
	deadlineAt    time.Time
	idleTimeout   time.Duration

	nowFn          func() time.Time // nil in production (uses real monotonic + wall clock)
	startMono      time.Time        // retains Go monotonic reading in production
	deadlineRemain time.Duration    // monotonic cap from startMono to deadlineAt

	mu          sync.Mutex
	lifecycle   string
	activeOp    *activeRecord
	idleSince   time.Time // wall timestamp for wire reporting
	idleMono    time.Time // monotonic anchor (production only) for jump-proof idle elapsed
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

	var startMono, nowWall time.Time
	if cfg.Now == nil {
		startMono = time.Now() // keeps monotonic clock reading
		nowWall = startMono.UTC()
	} else {
		nowWall = cfg.Now().UTC()
	}
	deadlineAt := cfg.DeadlineAt.UTC()
	remain := deadlineAt.Sub(nowWall)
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
		sandboxID:      cfg.SandboxID,
		podUID:         cfg.PodUID,
		daemonVersion:  version,
		workRoot:       workRoot,
		deadlineAt:     deadlineAt,
		idleTimeout:    cfg.IdleTimeout,
		nowFn:          cfg.Now,
		startMono:      startMono,
		deadlineRemain: remain,
		lifecycle:      daemonv1.LifecycleRunning,
		idleSince:      nowWall,
		idleMono:       startMono,
		shutdownCh:     make(chan ShutdownEvent, 1),
		timerWakeCh:    make(chan struct{}, 1),
	}, nil
}

func (s *StateMachine) wallNow() time.Time {
	if s.nowFn != nil {
		return s.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (s *StateMachine) idleElapsedLocked(nowWall time.Time) time.Duration {
	if s.nowFn != nil {
		return nowWall.Sub(s.idleSince)
	}
	return time.Since(s.idleMono)
}

func (s *StateMachine) deadlineRemainingLocked(nowWall time.Time) time.Duration {
	wallRem := s.deadlineAt.Sub(nowWall)
	if s.nowFn != nil {
		return wallRem
	}
	monoRem := s.deadlineRemain - time.Since(s.startMono)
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
	now := s.wallNow()
	d := s.deadlineRemainingLocked(now)
	if s.lifecycle == daemonv1.LifecycleRunning && s.activeOp == nil {
		idleRem := s.idleTimeout - s.idleElapsedLocked(now)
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

// beginShutdownLocked applies the single terminal transition and returns any active
// cancel callback to invoke AFTER releasing mu.
func (s *StateMachine) beginShutdownLocked(now time.Time, nextLifecycle, fenceReason, stopReason string, exitCode int, grace time.Duration) context.CancelFunc {
	s.lifecycle = nextLifecycle
	t := now
	r := fenceReason
	s.fencedAt = &t
	s.fenceReason = &r

	if s.shutdown != nil {
		return nil
	}
	ev := ShutdownEvent{Reason: stopReason, ExitCode: exitCode, Grace: grace}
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

func (s *StateMachine) checkDeadlineLocked(now time.Time) (bool, context.CancelFunc) {
	if s.deadlineRemainingLocked(now) > 0 {
		return false, nil
	}
	if s.lifecycle == daemonv1.LifecycleDeadlineExpired {
		return true, nil
	}
	cancel := s.beginShutdownLocked(
		now,
		daemonv1.LifecycleDeadlineExpired,
		daemonv1.FenceReasonDeadlineExceeded,
		daemonv1.StopReasonDeadlineExceeded,
		daemonv1.ExitCodeDeadlineExceeded,
		time.Duration(daemonv1.DefaultGraceSeconds)*time.Second,
	)
	return true, cancel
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
	s.mu.Lock()
	now := s.wallNow()
	_, cancel := s.checkDeadlineLocked(now)
	var fencedAtStr, fenceReasonStr *string
	if s.fencedAt != nil {
		v := daemonv1.FormatTimestamp(*s.fencedAt)
		fencedAtStr = &v
	}
	if s.fenceReason != nil {
		v := *s.fenceReason
		fenceReasonStr = &v
	}
	resp := daemonv1.StatusResponse{
		Lifecycle:   s.lifecycle,
		ActiveOp:    s.activeOpWireLocked(),
		IdleSince:   daemonv1.FormatTimestamp(s.idleSince),
		FencedAt:    fencedAtStr,
		FenceReason: fenceReasonStr,
		DeadlineAt:  daemonv1.FormatTimestamp(s.deadlineAt),
		ServerTime:  daemonv1.FormatTimestamp(now),
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return resp
}

// ReadySnapshot returns GET /v1/ready when lifecycle == running, else 409. Never resets idleSince.
func (s *StateMachine) ReadySnapshot() (daemonv1.ReadyResponse, *daemonv1.ErrorResponse, int) {
	s.mu.Lock()
	now := s.wallNow()
	_, cancel := s.checkDeadlineLocked(now)
	if s.lifecycle != daemonv1.LifecycleRunning {
		errResp, code := s.lifecycleRejectionLocked()
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return daemonv1.ReadyResponse{}, errResp, code
	}
	resp := daemonv1.ReadyResponse{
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
	s.mu.Unlock()
	return resp, nil, http.StatusOK
}

// TryAcquireActivity atomically claims the single active operation slot in memory.
func (s *StateMachine) TryAcquireActivity(parent context.Context, kind, id string) (context.Context, func(), *daemonv1.ErrorResponse, int) {
	if parent == nil {
		parent = context.Background()
	}
	s.mu.Lock()
	now := s.wallNow()
	expired, cancelPending := s.checkDeadlineLocked(now)
	if expired || s.lifecycle != daemonv1.LifecycleRunning {
		errResp, code := s.lifecycleRejectionLocked()
		s.mu.Unlock()
		if cancelPending != nil {
			cancelPending()
		}
		return nil, nil, errResp, code
	}
	if s.activeOp != nil {
		errResp := s.busyErrorLocked()
		s.mu.Unlock()
		return nil, nil, errResp, http.StatusConflict
	}
	opCtx, cancel := context.WithCancel(parent)
	doneCh := make(chan struct{})
	rec := &activeRecord{kind: kind, id: id, startedAt: now, cancel: cancel}
	s.activeOp = rec
	s.activeDone = doneCh
	s.notifyTimerLocked()
	s.mu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			cancel()
			s.mu.Lock()
			if s.activeOp == rec {
				s.activeOp = nil
				if s.nowFn == nil {
					t := time.Now()
					s.idleMono = t
					s.idleSince = t.UTC()
				} else {
					s.idleSince = s.nowFn().UTC()
				}
				close(doneCh)
				s.activeDone = nil
				s.notifyTimerLocked()
			}
			s.mu.Unlock()
		})
	}
	return opCtx, release, nil, http.StatusOK
}

// IdleFence runs the atomic conditional idle-fence rule shared by HTTP idle-fence
// and the local daemon timer. Entering idle_fenced keeps the daemon alive and queryable.
func (s *StateMachine) IdleFence() (daemonv1.IdleFenceResponse, *daemonv1.ErrorResponse, int) {
	s.mu.Lock()
	now := s.wallNow()
	_, cancel := s.checkDeadlineLocked(now)
	if s.lifecycle != daemonv1.LifecycleRunning {
		resp := daemonv1.IdleFenceResponse{
			Fenced:    true,
			Reason:    *s.fenceReason,
			FencedAt:  daemonv1.FormatTimestamp(*s.fencedAt),
			IdleSince: daemonv1.FormatTimestamp(s.idleSince),
		}
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return resp, nil, http.StatusOK
	}
	if s.activeOp != nil {
		errResp := s.busyErrorLocked()
		s.mu.Unlock()
		return daemonv1.IdleFenceResponse{}, errResp, http.StatusConflict
	}
	elapsed := s.idleElapsedLocked(now)
	if elapsed < s.idleTimeout {
		remMs := (s.idleTimeout - elapsed).Milliseconds()
		if remMs < 1 {
			remMs = 1
		}
		errResp := &daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeNotIdle,
			Message: "idle timeout has not elapsed",
			Details: map[string]any{
				"idleSince":       daemonv1.FormatTimestamp(s.idleSince),
				"idleRemainingMs": remMs,
			},
		}
		s.mu.Unlock()
		return daemonv1.IdleFenceResponse{}, errResp, http.StatusConflict
	}
	t := now
	reason := daemonv1.FenceReasonIdleTimeout
	s.lifecycle = daemonv1.LifecycleIdleFenced
	s.fencedAt = &t
	s.fenceReason = &reason
	s.notifyTimerLocked()
	resp := daemonv1.IdleFenceResponse{
		Fenced:    true,
		Reason:    reason,
		FencedAt:  daemonv1.FormatTimestamp(t),
		IdleSince: daemonv1.FormatTimestamp(s.idleSince),
	}
	s.mu.Unlock()
	return resp, nil, http.StatusOK
}

// Stop handles POST /v1/lifecycle/stop (and OS signals via TriggerSignalStop).
func (s *StateMachine) Stop(reason string, grace time.Duration) (daemonv1.StopResponse, *daemonv1.ErrorResponse, int) {
	if !daemonv1.IsValidStopReason(reason) {
		return daemonv1.StopResponse{}, &daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "unsupported stop reason",
		}, http.StatusBadRequest
	}
	s.mu.Lock()
	now := s.wallNow()
	expired, cancel := s.checkDeadlineLocked(now)
	if reason == daemonv1.StopReasonReclaimIdleFenced && s.lifecycle != daemonv1.LifecycleIdleFenced {
		errResp := &daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeNotIdleFenced,
			Message: "sandbox is not in idle_fenced state",
			Details: map[string]any{"lifecycle": s.lifecycle},
		}
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return daemonv1.StopResponse{}, errResp, http.StatusConflict
	}
	if !expired {
		fenceReason := daemonv1.FenceReasonExplicitStop
		if s.lifecycle == daemonv1.LifecycleIdleFenced {
			fenceReason = daemonv1.FenceReasonIdleTimeout
		}
		cancel = s.beginShutdownLocked(now, daemonv1.LifecycleStopping, fenceReason, reason, daemonv1.ExitCodeGracefulStop, grace)
	}
	resp := daemonv1.StopResponse{
		Accepted:  true,
		Lifecycle: s.lifecycle,
		Reason:    reason,
		StoppedAt: daemonv1.FormatTimestamp(now),
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return resp, nil, http.StatusOK
}

// TriggerSignalStop initiates graceful shutdown on SIGTERM/SIGINT (exit 0 unless already expired).
func (s *StateMachine) TriggerSignalStop() {
	_, _, _ = s.Stop(daemonv1.StopReasonDeletedByCaller, time.Duration(daemonv1.DefaultGraceSeconds)*time.Second)
}

// CheckLocalTimers evaluates deadlineAt (exit 124) and local idle fence (stays alive).
func (s *StateMachine) CheckLocalTimers() {
	s.mu.Lock()
	now := s.wallNow()
	expired, cancel := s.checkDeadlineLocked(now)
	shouldFence := !expired && s.lifecycle == daemonv1.LifecycleRunning && s.activeOp == nil && s.idleElapsedLocked(now) >= s.idleTimeout
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if shouldFence {
		_, _, _ = s.IdleFence()
	}
}
