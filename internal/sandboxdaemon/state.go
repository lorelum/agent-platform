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
	SandboxID            string
	PodUID               string
	DaemonVersion        string
	WorkRoot             string
	DeadlineAt           time.Time
	IdleTimeout          time.Duration
	WorkspacePreexisting bool
	// Now overrides time.Now for deterministic tests; defaults to time.Now.
	Now func() time.Time
}

// StateMachine coordinates lifecycle, single-activity mutual exclusion, atomic
// conditional idle fencing, and shutdown triggers strictly in memory under a short mutex.
// No disk or network I/O is ever performed while holding mu.
type StateMachine struct {
	sandboxID            string
	podUID               string
	daemonVersion        string
	workRoot             string
	deadlineAt           time.Time
	idleTimeout          time.Duration
	workspacePreexisting bool

	nowFn            func() time.Time
	useMonotonicWall bool
	startMono        time.Time
	startWall        time.Time

	mu          sync.Mutex
	lifecycle   string
	activeOp    *activeRecord
	idleSince   time.Time
	fencedAt    *time.Time
	fenceReason *string
	shutdown    *ShutdownEvent
	shutdownCh  chan ShutdownEvent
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
	useMono := false
	if nowFn == nil {
		nowFn = time.Now
		useMono = true
	}
	now := nowFn().UTC()
	if !cfg.DeadlineAt.After(now) {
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
		sandboxID:            cfg.SandboxID,
		podUID:               cfg.PodUID,
		daemonVersion:        version,
		workRoot:             workRoot,
		deadlineAt:           cfg.DeadlineAt.UTC(),
		idleTimeout:          cfg.IdleTimeout,
		workspacePreexisting: cfg.WorkspacePreexisting,
		nowFn:                nowFn,
		useMonotonicWall:     useMono,
		startMono:            time.Now(),
		startWall:            now,
		lifecycle:            daemonv1.LifecycleRunning,
		idleSince:            now,
		shutdownCh:           make(chan ShutdownEvent, 1),
	}, nil
}

// nowLocked computes a monotonic-guarded UTC timestamp when using the real clock
// so backward wall-clock jumps cannot disable deadlineAt or idleTimeout.
func (s *StateMachine) nowLocked() time.Time {
	if s.useMonotonicWall {
		elapsed := time.Since(s.startMono)
		if elapsed < 0 {
			elapsed = 0
		}
		monoWall := s.startWall.Add(elapsed)
		wall := time.Now().UTC()
		if wall.After(monoWall) {
			return wall
		}
		return monoWall
	}
	return s.nowFn().UTC()
}

// ShutdownChan emits at most one authoritative ShutdownEvent when stop or deadline triggers.
func (s *StateMachine) ShutdownChan() <-chan ShutdownEvent {
	return s.shutdownCh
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

func (s *StateMachine) triggerShutdownLocked(ev ShutdownEvent) {
	if s.shutdown != nil {
		return
	}
	s.shutdown = &ev
	if s.activeOp != nil && s.activeOp.cancel != nil {
		s.activeOp.cancel()
	}
	select {
	case s.shutdownCh <- ev:
	default:
	}
}

// CheckDeadlineLocked checks deadlineAt under mu; returns true if expired.
func (s *StateMachine) checkDeadlineLocked(now time.Time) bool {
	if !now.Before(s.deadlineAt) {
		if s.lifecycle != daemonv1.LifecycleDeadlineExpired && s.lifecycle != daemonv1.LifecycleStopping {
			s.lifecycle = daemonv1.LifecycleDeadlineExpired
			t := now
			reason := daemonv1.FenceReasonDeadlineExceeded
			if s.fencedAt == nil {
				s.fencedAt = &t
				s.fenceReason = &reason
			}
		}
		s.triggerShutdownLocked(ShutdownEvent{
			Reason:   daemonv1.StopReasonDeadlineExceeded,
			ExitCode: daemonv1.ExitCodeDeadlineExceeded,
			Grace:    time.Duration(daemonv1.DefaultGraceSeconds) * time.Second,
		})
		return true
	}
	return false
}

// Status returns an atomic read-only snapshot. Never resets idleSince.
func (s *StateMachine) Status() daemonv1.StatusResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowLocked()
	s.checkDeadlineLocked(now)
	var fencedAtStr *string
	if s.fencedAt != nil {
		v := daemonv1.FormatTimestamp(*s.fencedAt)
		fencedAtStr = &v
	}
	var fenceReasonStr *string
	if s.fenceReason != nil {
		v := *s.fenceReason
		fenceReasonStr = &v
	}
	return daemonv1.StatusResponse{
		Lifecycle:   s.lifecycle,
		ActiveOp:    s.activeOpWireLocked(),
		IdleSince:   daemonv1.FormatTimestamp(s.idleSince),
		FencedAt:    fencedAtStr,
		FenceReason: fenceReasonStr,
		DeadlineAt:  daemonv1.FormatTimestamp(s.deadlineAt),
		ServerTime:  daemonv1.FormatTimestamp(now),
	}
}

// ReadySnapshot returns the GET /v1/ready response when lifecycle == running,
// or an explicit 409/500 error envelope otherwise. Never resets idleSince.
func (s *StateMachine) ReadySnapshot() (daemonv1.ReadyResponse, *daemonv1.ErrorResponse, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowLocked()
	s.checkDeadlineLocked(now)
	if s.lifecycle != daemonv1.LifecycleRunning {
		errResp, code := s.lifecycleRejectionLocked()
		return daemonv1.ReadyResponse{}, errResp, code
	}
	return daemonv1.ReadyResponse{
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
		WorkspacePreexisting: s.workspacePreexisting,
		ActiveOp:             s.activeOpWireLocked(),
	}, nil, http.StatusOK
}

func (s *StateMachine) lifecycleRejectionLocked() (*daemonv1.ErrorResponse, int) {
	switch s.lifecycle {
	case daemonv1.LifecycleIdleFenced:
		details := map[string]any{}
		if s.fencedAt != nil {
			details["fencedAt"] = daemonv1.FormatTimestamp(*s.fencedAt)
		}
		if s.fenceReason != nil {
			details["fenceReason"] = *s.fenceReason
		}
		return &daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeIdleFenced,
			Message: "sandbox is fenced for idle reclaim",
			Details: details,
		}, http.StatusConflict
	case daemonv1.LifecycleStopping:
		return &daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeStopping,
			Message: "sandbox is stopping",
		}, http.StatusConflict
	case daemonv1.LifecycleDeadlineExpired:
		return &daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeDeadlineExpired,
			Message: "sandbox deadline has expired",
		}, http.StatusConflict
	default:
		return &daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeDaemonUnhealthy,
			Message: "sandbox daemon is unhealthy",
		}, http.StatusInternalServerError
	}
}

// TryAcquireActivity atomically claims the single active operation slot in memory.
// A4 (upload/export) and A5 (exec) share this exact arbitration against idle-fence.
// The returned context is cancelled immediately if explicit stop or deadlineAt fires;
// callers must invoke release() when the operation finishes to free the slot and reset idleSince.
func (s *StateMachine) TryAcquireActivity(parent context.Context, kind, id string) (context.Context, func(), *daemonv1.ErrorResponse, int) {
	if parent == nil {
		parent = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowLocked()
	if s.checkDeadlineLocked(now) || s.lifecycle != daemonv1.LifecycleRunning {
		errResp, code := s.lifecycleRejectionLocked()
		return nil, nil, errResp, code
	}
	if s.activeOp != nil {
		return nil, nil, &daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeBusy,
			Message: "another operation is currently active",
			Details: map[string]any{
				"activeOp":  s.activeOpWireLocked(),
				"idleSince": daemonv1.FormatTimestamp(s.idleSince),
			},
		}, http.StatusConflict
	}
	opCtx, cancel := context.WithCancel(parent)
	doneCh := make(chan struct{})
	rec := &activeRecord{
		kind:      kind,
		id:        id,
		startedAt: now,
		cancel:    cancel,
	}
	s.activeOp = rec
	s.activeDone = doneCh

	var once sync.Once
	release := func() {
		once.Do(func() {
			cancel()
			s.mu.Lock()
			if s.activeOp == rec {
				s.activeOp = nil
				s.idleSince = s.nowLocked()
				close(doneCh)
				s.activeDone = nil
			}
			s.mu.Unlock()
		})
	}
	return opCtx, release, nil, http.StatusOK
}

// IdleFence executes the atomic conditional idle-fence rule shared by
// POST /v1/lifecycle/idle-fence and the local daemon idle timer.
// Entering idle_fenced keeps the daemon alive and queryable until explicit stop or deadlineAt.
func (s *StateMachine) IdleFence() (daemonv1.IdleFenceResponse, *daemonv1.ErrorResponse, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowLocked()
	s.checkDeadlineLocked(now)

	switch s.lifecycle {
	case daemonv1.LifecycleIdleFenced:
		return daemonv1.IdleFenceResponse{
			Fenced:    true,
			Reason:    daemonv1.FenceReasonIdleTimeout,
			FencedAt:  daemonv1.FormatTimestamp(*s.fencedAt),
			IdleSince: daemonv1.FormatTimestamp(s.idleSince),
		}, nil, http.StatusOK
	case daemonv1.LifecycleDeadlineExpired:
		return daemonv1.IdleFenceResponse{
			Fenced:    true,
			Reason:    daemonv1.FenceReasonDeadlineExceeded,
			FencedAt:  daemonv1.FormatTimestamp(*s.fencedAt),
			IdleSince: daemonv1.FormatTimestamp(s.idleSince),
		}, nil, http.StatusOK
	case daemonv1.LifecycleStopping:
		fenced := now
		if s.fencedAt != nil {
			fenced = *s.fencedAt
		}
		return daemonv1.IdleFenceResponse{
			Fenced:    true,
			Reason:    daemonv1.FenceReasonExplicitStop,
			FencedAt:  daemonv1.FormatTimestamp(fenced),
			IdleSince: daemonv1.FormatTimestamp(s.idleSince),
		}, nil, http.StatusOK
	case daemonv1.LifecycleUnhealthy:
		fenced := now
		if s.fencedAt != nil {
			fenced = *s.fencedAt
		}
		return daemonv1.IdleFenceResponse{
			Fenced:    true,
			Reason:    daemonv1.FenceReasonDaemonUnhealthy,
			FencedAt:  daemonv1.FormatTimestamp(fenced),
			IdleSince: daemonv1.FormatTimestamp(s.idleSince),
		}, nil, http.StatusOK
	}

	// Active operation wins over idle fence.
	if s.activeOp != nil {
		return daemonv1.IdleFenceResponse{}, &daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeBusy,
			Message: "another operation is currently active",
			Details: map[string]any{
				"activeOp":  s.activeOpWireLocked(),
				"idleSince": daemonv1.FormatTimestamp(s.idleSince),
			},
		}, http.StatusConflict
	}

	elapsed := now.Sub(s.idleSince)
	if elapsed < s.idleTimeout {
		remainingMs := (s.idleTimeout - elapsed).Milliseconds()
		if remainingMs < 1 {
			remainingMs = 1
		}
		return daemonv1.IdleFenceResponse{}, &daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeNotIdle,
			Message: "idle timeout has not elapsed",
			Details: map[string]any{
				"idleSince":       daemonv1.FormatTimestamp(s.idleSince),
				"idleRemainingMs": remainingMs,
			},
		}, http.StatusConflict
	}

	// Idle wins: atomically fence without exiting the daemon process.
	t := now
	reason := daemonv1.FenceReasonIdleTimeout
	s.lifecycle = daemonv1.LifecycleIdleFenced
	s.fencedAt = &t
	s.fenceReason = &reason
	return daemonv1.IdleFenceResponse{
		Fenced:    true,
		Reason:    reason,
		FencedAt:  daemonv1.FormatTimestamp(t),
		IdleSince: daemonv1.FormatTimestamp(s.idleSince),
	}, nil, http.StatusOK
}

// Stop handles POST /v1/lifecycle/stop.
// reclaim_idle_fenced requires lifecycle == idle_fenced (prevents bypassing conditional idle-fence).
// Other valid reasons unconditionally cancel any active operation and trigger graceful shutdown (exit 0).
func (s *StateMachine) Stop(reason string, grace time.Duration) (daemonv1.StopResponse, *daemonv1.ErrorResponse, int) {
	if !daemonv1.IsValidStopReason(reason) {
		return daemonv1.StopResponse{}, &daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeInvalidArgument,
			Message: "unsupported stop reason",
		}, http.StatusBadRequest
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowLocked()
	s.checkDeadlineLocked(now)

	if reason == daemonv1.StopReasonReclaimIdleFenced && s.lifecycle != daemonv1.LifecycleIdleFenced {
		return daemonv1.StopResponse{}, &daemonv1.ErrorResponse{
			Code:    daemonv1.ErrCodeNotIdleFenced,
			Message: "sandbox is not in idle_fenced state",
			Details: map[string]any{"lifecycle": s.lifecycle},
		}, http.StatusConflict
	}

	if s.lifecycle != daemonv1.LifecycleDeadlineExpired {
		s.lifecycle = daemonv1.LifecycleStopping
	}
	if s.fencedAt == nil {
		t := now
		r := daemonv1.FenceReasonExplicitStop
		s.fencedAt = &t
		s.fenceReason = &r
	}
	exitCode := daemonv1.ExitCodeGracefulStop
	if s.lifecycle == daemonv1.LifecycleDeadlineExpired {
		exitCode = daemonv1.ExitCodeDeadlineExceeded
	}
	s.triggerShutdownLocked(ShutdownEvent{
		Reason:   reason,
		ExitCode: exitCode,
		Grace:    grace,
	})
	return daemonv1.StopResponse{
		Accepted:  true,
		Lifecycle: s.lifecycle,
		Reason:    reason,
		StoppedAt: daemonv1.FormatTimestamp(now),
	}, nil, http.StatusOK
}

// CheckLocalTimers evaluates both absolute deadlineAt (triggers exit 124) and local
// idle timeout (uses the exact same atomic IdleFence rule, staying alive & queryable).
func (s *StateMachine) CheckLocalTimers() {
	s.mu.Lock()
	now := s.nowLocked()
	expired := s.checkDeadlineLocked(now)
	shouldCheckIdle := !expired && s.lifecycle == daemonv1.LifecycleRunning && s.activeOp == nil && now.Sub(s.idleSince) >= s.idleTimeout
	s.mu.Unlock()
	if shouldCheckIdle {
		_, _, _ = s.IdleFence()
	}
}

// TriggerSignalStop initiates graceful shutdown on SIGTERM/SIGINT with exit code 0.
func (s *StateMachine) TriggerSignalStop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowLocked()
	if s.checkDeadlineLocked(now) {
		return
	}
	if s.lifecycle != daemonv1.LifecycleStopping {
		s.lifecycle = daemonv1.LifecycleStopping
	}
	if s.fencedAt == nil {
		t := now
		r := daemonv1.FenceReasonExplicitStop
		s.fencedAt = &t
		s.fenceReason = &r
	}
	s.triggerShutdownLocked(ShutdownEvent{
		Reason:   daemonv1.StopReasonDeletedByCaller,
		ExitCode: daemonv1.ExitCodeGracefulStop,
		Grace:    time.Duration(daemonv1.DefaultGraceSeconds) * time.Second,
	})
}
