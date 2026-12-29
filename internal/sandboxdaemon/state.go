package sandboxdaemon

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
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
	Network       string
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
	sandboxID                 string
	podUID                    string
	daemonVersion             string
	workRoot                  string
	network                   string
	gatewayInjectionSupported bool
	deadlineAt                time.Time // UTC wall-clock deadline
	deadlineMono              time.Time // monotonic upper bound derived from startup time.Now()
	idleTimeout               time.Duration
	nowFn                     func() time.Time

	mu            sync.Mutex
	lifecycle     string
	activeOp      *activeRecord
	idleSince     time.Time // raw nowFn() value (retains monotonic reading in production)
	fencedAt      *time.Time
	fenceReason   *string
	shutdown      *ShutdownEvent
	shutdownCh    chan ShutdownEvent
	timerWakeCh   chan struct{}
	activeDone    chan struct{}
	uploads       map[string]*uploadRecord
	fencedUploads map[string]struct{}
	execs         map[string]*execRecord
	fencedExecs   map[string]struct{}
}

type uploadRecord struct {
	uploadKey         string
	mode              string
	target            string
	contentSHA256     string
	uploadDeadlineAt  time.Time
	status            string
	compressedBytes   int64
	uncompressedBytes int64
	entryCount        int
	committedAt       *time.Time
	errorCode         string
	errorHTTPStatus   int
	errorMessage      string
}

func (u *uploadRecord) toWire() daemonv1.UploadState {
	var committedAt *string
	if u.committedAt != nil {
		s := daemonv1.FormatTimestamp(*u.committedAt)
		committedAt = &s
	}
	var errCode *string
	if u.errorCode != "" {
		c := u.errorCode
		errCode = &c
	}
	return daemonv1.UploadState{
		UploadKey:         u.uploadKey,
		Mode:              u.mode,
		Target:            u.target,
		ContentSHA256:     u.contentSHA256,
		Status:            u.status,
		Source:            daemonv1.SourceSandbox,
		CompressedBytes:   u.compressedBytes,
		UncompressedBytes: u.uncompressedBytes,
		EntryCount:        u.entryCount,
		CommittedAt:       committedAt,
		ErrorCode:         errCode,
	}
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
	network := cfg.Network
	if network == "" {
		network = daemonv1.NetworkNone
	}
	if !daemonv1.IsValidNetwork(network) {
		return nil, errors.New("sandboxdaemon: invalid network mode")
	}
	return &StateMachine{
		sandboxID:                 cfg.SandboxID,
		podUID:                    cfg.PodUID,
		daemonVersion:             version,
		workRoot:                  workRoot,
		network:                   network,
		gatewayInjectionSupported: daemonv1.NetworkRequiresGateway(network),
		deadlineAt:                deadlineAt,
		deadlineMono:              now.Add(remain),
		idleTimeout:               cfg.IdleTimeout,
		nowFn:                     nowFn,
		lifecycle:                 daemonv1.LifecycleRunning,
		idleSince:                 now,
		shutdownCh:                make(chan ShutdownEvent, 1),
		timerWakeCh:               make(chan struct{}, 1),
		uploads:                   make(map[string]*uploadRecord),
		fencedUploads:             make(map[string]struct{}),
		execs:                     make(map[string]*execRecord),
		fencedExecs:               make(map[string]struct{}),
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
		if s.activeOp.kind == daemonv1.ActiveOpKindExec {
			if rec, ok := s.execs[s.activeOp.id]; ok {
				termBy := daemonv1.TerminatedBySandboxStop
				timedOut := false
				if nextLifecycle == daemonv1.LifecycleDeadlineExpired {
					termBy = daemonv1.TerminatedBySandboxDeadline
					timedOut = true
				}
				s.requestExecCancelLocked(rec, execCancelIntent{
					terminatedBy: termBy,
					timedOut:     timedOut,
					grace:        grace,
				})
			}
		}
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
			ExecMaxTimeoutSeconds:     daemonv1.ExecMaxTimeoutSeconds,
			ProtocolVersion:           daemonv1.ProtocolVersion,
			SandboxID:                 s.sandboxID,
			PodUID:                    s.podUID,
			DaemonVersion:             s.daemonVersion,
			Lifecycle:                 s.lifecycle,
			DeadlineAt:                daemonv1.FormatTimestamp(s.deadlineAt),
			IdleTimeoutSeconds:        int(s.idleTimeout / time.Second),
			IdleSince:                 daemonv1.FormatTimestamp(s.idleSince),
			ServerTime:                daemonv1.FormatTimestamp(now),
			WorkRoot:                  s.workRoot,
			WorkspacePreexisting:      false,
			ActiveOp:                  s.activeOpWireLocked(),
			Network:                   s.network,
			GatewayInjectionSupported: s.gatewayInjectionSupported,
		}
		return cancel
	})
	return resp, errResp, code
}

// DeadlineAt returns the sandbox's immutable UTC absolute deadline.
func (s *StateMachine) DeadlineAt() time.Time { return s.deadlineAt }

// Now returns the state machine's current clock reading.
func (s *StateMachine) Now() time.Time { return s.nowFn() }

// TryAcquireActivity atomically claims the single active operation slot in memory.
func (s *StateMachine) TryAcquireActivity(parent context.Context, kind, id string) (context.Context, func(), *daemonv1.ErrorResponse, int) {
	return s.tryAcquireActivity(parent, kind, id, true)
}

func (s *StateMachine) tryAcquireActivity(parent context.Context, kind, id string, renewIdle bool) (context.Context, func(), *daemonv1.ErrorResponse, int) {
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
		opCtx, release, errResp, code = s.acquireActivityLocked(parent, kind, id, now, renewIdle)
		return cancelPending
	})
	return opCtx, release, errResp, code
}

func (s *StateMachine) acquireActivityLocked(parent context.Context, kind, id string, now time.Time, renewIdle bool) (context.Context, func(), *daemonv1.ErrorResponse, int) {
	if s.lifecycle != daemonv1.LifecycleRunning {
		errResp, code := s.lifecycleRejectionLocked()
		return nil, nil, errResp, code
	}
	if s.activeOp != nil {
		return nil, nil, s.busyErrorLocked(), http.StatusConflict
	}
	opCtx, cancel := context.WithCancel(parent)
	doneCh := make(chan struct{})
	rec := &activeRecord{kind: kind, id: id, startedAt: now, cancel: cancel}
	s.activeOp = rec
	s.activeDone = doneCh
	s.notifyTimerLocked()

	var once sync.Once
	release := func() {
		once.Do(func() {
			cancel()
			s.withLock(func(relNow time.Time) context.CancelFunc {
				if !renewIdle {
					relNow = s.idleSince
				}
				s.releaseActiveRecordLocked(rec, doneCh, relNow)
				return nil
			})
		})
	}
	return opCtx, release, nil, http.StatusOK
}

func (s *StateMachine) releaseActiveRecordLocked(rec *activeRecord, doneCh chan struct{}, now time.Time) {
	if s.activeOp == rec {
		s.activeOp = nil
		s.idleSince = now
		close(doneCh)
		s.activeDone = nil
		s.notifyTimerLocked()
	}
}

// UploadBeginParams supplies validated upload metadata for atomic in-memory admission.
type UploadBeginParams struct {
	UploadKey        string
	Mode             string
	Target           string
	ContentSHA256    string
	UploadDeadlineAt time.Time
}

// UploadSession tracks an admitted in-flight upload holding the single daemon activity slot.
type UploadSession struct {
	OpCtx            context.Context
	UploadDeadlineAt time.Time
	SandboxDeadline  time.Time
	release          func()
	key              string
	sm               *StateMachine
}

// CanCommit re-verifies lifecycle, sandbox deadline, and upload deadline under lock
// right before performing the final atomic rename.
func (u *UploadSession) CanCommit() (*daemonv1.ErrorResponse, int) {
	var (
		errResp *daemonv1.ErrorResponse
		code    int
	)
	u.sm.withLock(func(now time.Time) context.CancelFunc {
		cancelPending := u.sm.checkDeadlineLocked(now)
		if u.sm.lifecycle != daemonv1.LifecycleRunning {
			errResp, code = u.sm.lifecycleRejectionLocked()
			return cancelPending
		}
		if !now.Before(u.UploadDeadlineAt) {
			errResp = &daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeUploadDeadlineExceeded,
				Message: "upload deadline exceeded before commit",
			}
			code = http.StatusRequestTimeout
			return cancelPending
		}
		return cancelPending
	})
	return errResp, code
}

// Commit unconditionally records the committed receipt AFTER the atomic rename has
// succeeded on disk and releases the single activity slot.
func (u *UploadSession) Commit(compressedBytes, uncompressedBytes int64, entryCount int) daemonv1.UploadState {
	var wire daemonv1.UploadState
	u.sm.withLock(func(now time.Time) context.CancelFunc {
		t := now.UTC()
		if rec, ok := u.sm.uploads[u.key]; ok {
			rec.status = daemonv1.UploadStatusCommitted
			rec.compressedBytes = compressedBytes
			rec.uncompressedBytes = uncompressedBytes
			rec.entryCount = entryCount
			rec.committedAt = &t
			rec.errorCode = ""
			rec.errorHTTPStatus = 0
			rec.errorMessage = ""
			wire = rec.toWire()
		}
		return nil
	})
	u.release()
	return wire
}

// Fail records a deterministic pre-commit failure and releases the single activity slot.
func (u *UploadSession) Fail(httpStatus int, errCode, message string) {
	u.sm.withLock(func(_ time.Time) context.CancelFunc {
		if rec, ok := u.sm.uploads[u.key]; ok && rec.status == daemonv1.UploadStatusReceiving {
			rec.status = daemonv1.UploadStatusFailed
			rec.errorCode = errCode
			rec.errorHTTPStatus = httpStatus
			rec.errorMessage = message
		}
		return nil
	})
	u.release()
}

// BeginUpload atomically arbitrates fenced tombstones, dedup/replay, deadline, and single-activity
// ownership under the short mutex (zero I/O).
func (s *StateMachine) BeginUpload(parent context.Context, params UploadBeginParams) (session *UploadSession, replay *daemonv1.UploadState, errResp *daemonv1.ErrorResponse, code int) {
	if parent == nil {
		parent = context.Background()
	}
	code = http.StatusOK
	s.withLock(func(now time.Time) context.CancelFunc {
		cancelPending := s.checkDeadlineLocked(now)
		if _, fenced := s.fencedUploads[params.UploadKey]; fenced {
			errResp = &daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeUploadFenced,
				Message: "upload key was fenced as absent",
			}
			code = http.StatusConflict
			return cancelPending
		}
		if existing, ok := s.uploads[params.UploadKey]; ok {
			if existing.mode != params.Mode || existing.target != params.Target || existing.contentSHA256 != params.ContentSHA256 {
				errResp = &daemonv1.ErrorResponse{
					Code:    daemonv1.ErrCodeUploadConflict,
					Message: "upload key already exists with different parameters",
				}
				code = http.StatusConflict
				return cancelPending
			}
			switch existing.status {
			case daemonv1.UploadStatusCommitted:
				w := existing.toWire()
				replay = &w
				code = http.StatusOK
				return cancelPending
			case daemonv1.UploadStatusReceiving:
				errResp = &daemonv1.ErrorResponse{
					Code:    daemonv1.ErrCodeUploadInProgress,
					Message: "upload is currently in progress",
				}
				code = http.StatusConflict
				return cancelPending
			default:
				status := existing.errorHTTPStatus
				if status == 0 {
					status = http.StatusUnprocessableEntity
				}
				msg := existing.errorMessage
				if msg == "" {
					msg = "upload previously failed"
				}
				errResp = &daemonv1.ErrorResponse{
					Code:    existing.errorCode,
					Message: msg,
				}
				code = status
				return cancelPending
			}
		}

		if s.lifecycle != daemonv1.LifecycleRunning {
			errResp, code = s.lifecycleRejectionLocked()
			return cancelPending
		}
		if !now.Before(params.UploadDeadlineAt) {
			s.uploads[params.UploadKey] = &uploadRecord{
				uploadKey:        params.UploadKey,
				mode:             params.Mode,
				target:           params.Target,
				contentSHA256:    params.ContentSHA256,
				uploadDeadlineAt: params.UploadDeadlineAt.UTC(),
				status:           daemonv1.UploadStatusFailed,
				errorCode:        daemonv1.ErrCodeUploadDeadlineExceeded,
				errorHTTPStatus:  http.StatusRequestTimeout,
				errorMessage:     "upload deadline already exceeded",
			}
			errResp = &daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeUploadDeadlineExceeded,
				Message: "upload deadline already exceeded",
			}
			code = http.StatusRequestTimeout
			return cancelPending
		}

		opCtx, release, actErr, actCode := s.acquireActivityLocked(parent, daemonv1.ActiveOpKindUpload, params.UploadKey, now, true)
		if actErr != nil {
			errResp, code = actErr, actCode
			return cancelPending
		}
		s.uploads[params.UploadKey] = &uploadRecord{
			uploadKey:        params.UploadKey,
			mode:             params.Mode,
			target:           params.Target,
			contentSHA256:    params.ContentSHA256,
			uploadDeadlineAt: params.UploadDeadlineAt.UTC(),
			status:           daemonv1.UploadStatusReceiving,
		}
		session = &UploadSession{
			OpCtx:            opCtx,
			UploadDeadlineAt: params.UploadDeadlineAt.UTC(),
			SandboxDeadline:  s.deadlineAt,
			release:          release,
			key:              params.UploadKey,
			sm:               s,
		}
		return cancelPending
	})
	return session, replay, errResp, code
}

// GetUpload performs a read-only in-memory upload lookup. Never resets idleSince.
func (s *StateMachine) GetUpload(uploadKey string) (daemonv1.UploadState, *daemonv1.ErrorResponse, int) {
	var (
		wire    daemonv1.UploadState
		errResp *daemonv1.ErrorResponse
		code    = http.StatusOK
	)
	s.withLock(func(now time.Time) context.CancelFunc {
		cancel := s.checkDeadlineLocked(now)
		rec, ok := s.uploads[uploadKey]
		if !ok {
			errResp = &daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeUploadNotFound,
				Message: "upload key not found",
			}
			code = http.StatusNotFound
			return cancel
		}
		wire = rec.toWire()
		return cancel
	})
	return wire, errResp, code
}

// FenceUploadAbsent atomically verifies whether uploadKey exists; if absent, records an
// in-memory rejection tombstone so no late POST /v1/uploads/{uploadKey} can penetrate.
// Never resets idleSince.
func (s *StateMachine) FenceUploadAbsent(uploadKey string) daemonv1.UploadFenceAbsentResponse {
	var resp daemonv1.UploadFenceAbsentResponse
	s.withLock(func(now time.Time) context.CancelFunc {
		cancel := s.checkDeadlineLocked(now)
		if rec, ok := s.uploads[uploadKey]; ok {
			w := rec.toWire()
			resp = daemonv1.UploadFenceAbsentResponse{
				Existed: true,
				Fenced:  false,
				Upload:  &w,
			}
			return cancel
		}
		s.fencedUploads[uploadKey] = struct{}{}
		resp = daemonv1.UploadFenceAbsentResponse{
			Existed: false,
			Fenced:  true,
			Upload:  nil,
		}
		return cancel
	})
	return resp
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
		// already initiated shutdown into unhealthy state.
		if s.lifecycle == daemonv1.LifecycleUnhealthy && s.shutdown != nil {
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

// ---- A5 Exec state machine (short-lock, zero I/O under mu) ----

type execLogStream struct {
	emittedBytes  atomic.Int64
	retainedBytes atomic.Int64
	truncated     atomic.Bool
}

// snapshot loads counters in reverse of pumpLogStream's write order
// (emitted.Add -> retained.Store -> truncated.Store) so emitted >= retained
// holds for every concurrent read.
func (l *execLogStream) snapshot() (emitted, retained int64, truncated bool) {
	truncated = l.truncated.Load()
	retained = l.retainedBytes.Load()
	emitted = l.emittedBytes.Load()
	return emitted, retained, truncated
}

type execCancelIntent struct {
	terminatedBy string
	timedOut     bool
	grace        time.Duration
}

type execRecord struct {
	execID             string
	opKey              string
	requestFingerprint string
	effectiveDeadline  time.Time

	status       string
	exitCode     *int
	signal       *int
	timedOut     bool
	terminatedBy string
	reapClean    *bool
	startedAt    *time.Time
	finishedAt   *time.Time
	errorCode    string

	spawning      bool
	pgid          int
	pendingCancel *execCancelIntent
	cancelSent    bool
	cancelCh      chan execCancelIntent
	doneCh        chan struct{}

	stdout *execLogStream
	stderr *execLogStream
}

func (e *execRecord) toWire() daemonv1.ExecState {
	var exitCode *int
	if e.exitCode != nil {
		v := *e.exitCode
		exitCode = &v
	}
	var sig *int
	if e.signal != nil {
		v := *e.signal
		sig = &v
	}
	var termBy *string
	if e.terminatedBy != "" {
		v := e.terminatedBy
		termBy = &v
	}
	var reapClean *bool
	if e.reapClean != nil {
		v := *e.reapClean
		reapClean = &v
	}
	var startedAt *string
	if e.startedAt != nil {
		v := daemonv1.FormatTimestamp(*e.startedAt)
		startedAt = &v
	}
	var finishedAt *string
	if e.finishedAt != nil {
		v := daemonv1.FormatTimestamp(*e.finishedAt)
		finishedAt = &v
	}
	var errCode *string
	if e.errorCode != "" {
		v := e.errorCode
		errCode = &v
	}
	outEmitted, outRetained, outTrunc := e.stdout.snapshot()
	errEmitted, errRetained, errTrunc := e.stderr.snapshot()
	return daemonv1.ExecState{
		ExecID:              e.execID,
		OpKey:               e.opKey,
		RequestFingerprint:  e.requestFingerprint,
		Status:              e.status,
		Source:              daemonv1.SourceSandbox,
		ExitCode:            exitCode,
		Signal:              sig,
		TimedOut:            e.timedOut,
		TerminatedBy:        termBy,
		StdoutBytes:         outEmitted,
		StdoutRetainedBytes: outRetained,
		StdoutTruncated:     outTrunc,
		StderrBytes:         errEmitted,
		StderrRetainedBytes: errRetained,
		StderrTruncated:     errTrunc,
		ReapClean:           reapClean,
		StartedAt:           startedAt,
		FinishedAt:          finishedAt,
		ErrorCode:           errCode,
	}
}

// ExecSession holds an admitted in-flight Exec that owns the single daemon activity slot.
type ExecSession struct {
	ExecID            string
	EffectiveDeadline time.Time
	SandboxDeadline   time.Time
	rec               *execRecord
	release           func()
	sm                *StateMachine
}

// ExecBeginParams supplies validated exec metadata for atomic in-memory admission.
type ExecBeginParams struct {
	ExecID                string
	OpKey                 string
	RequestFingerprint    string
	EffectiveDeadline     time.Time
	InjectGateway         bool
	HasGatewayCredentials bool
}

// BeginExec atomically arbitrates fence-absent tombstones, dedup/replay, 256-exec cap,
// lifecycle, injectGateway, and single-activity slot ownership under the short mutex.
func (s *StateMachine) BeginExec(params ExecBeginParams) (session *ExecSession, replay *daemonv1.ExecState, errResp *daemonv1.ErrorResponse, code int) {
	code = http.StatusOK
	s.withLock(func(now time.Time) context.CancelFunc {
		cancelPending := s.checkDeadlineLocked(now)
		if _, fenced := s.fencedExecs[params.ExecID]; fenced {
			errResp = &daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeExecFenced,
				Message: "exec ID was fenced as absent",
			}
			code = http.StatusConflict
			return cancelPending
		}
		if existing, ok := s.execs[params.ExecID]; ok {
			if existing.requestFingerprint != params.RequestFingerprint || existing.opKey != params.OpKey {
				errResp = &daemonv1.ErrorResponse{
					Code:    daemonv1.ErrCodeExecConflict,
					Message: "exec ID already exists with different parameters",
				}
				code = http.StatusConflict
				return cancelPending
			}
			w := existing.toWire()
			replay = &w
			code = http.StatusOK
			return cancelPending
		}
		if len(s.execs) >= daemonv1.ExecMaxPerSandbox {
			errResp = &daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeExecLimitReached,
				Message: "maximum exec count reached for this sandbox",
			}
			code = http.StatusUnprocessableEntity
			return cancelPending
		}
		if s.lifecycle != daemonv1.LifecycleRunning {
			errResp, code = s.lifecycleRejectionLocked()
			return cancelPending
		}
		if params.InjectGateway && (!s.gatewayInjectionSupported || !params.HasGatewayCredentials) {
			errResp = &daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeInjectGatewayDisallowed,
				Message: "injectGateway is not allowed for this sandbox",
			}
			code = http.StatusUnprocessableEntity
			return cancelPending
		}
		_, release, actErr, actCode := s.acquireActivityLocked(context.Background(), daemonv1.ActiveOpKindExec, params.ExecID, now, true)
		if actErr != nil {
			errResp, code = actErr, actCode
			return cancelPending
		}
		effDeadline := params.EffectiveDeadline.UTC()
		if s.deadlineAt.Before(effDeadline) {
			effDeadline = s.deadlineAt
		}
		rec := &execRecord{
			execID:             params.ExecID,
			opKey:              params.OpKey,
			requestFingerprint: params.RequestFingerprint,
			effectiveDeadline:  effDeadline,
			status:             daemonv1.ExecStatusStarting,
			cancelCh:           make(chan execCancelIntent, 1),
			doneCh:             make(chan struct{}),
			stdout:             &execLogStream{},
			stderr:             &execLogStream{},
		}
		s.execs[params.ExecID] = rec
		session = &ExecSession{
			ExecID:            params.ExecID,
			EffectiveDeadline: effDeadline,
			SandboxDeadline:   s.deadlineAt,
			rec:               rec,
			release:           release,
			sm:                s,
		}
		return cancelPending
	})
	return session, replay, errResp, code
}

// requestExecCancelLocked records the first cancel/timeout/stop decision on rec.
// Repeated kills never overwrite the first decision or reset grace period.
func (s *StateMachine) requestExecCancelLocked(rec *execRecord, intent execCancelIntent) {
	if daemonv1.IsTerminalDaemonExecStatus(rec.status) {
		return
	}
	if rec.pendingCancel != nil || rec.cancelSent {
		return
	}
	if rec.pgid > 0 {
		rec.cancelSent = true
		select {
		case rec.cancelCh <- intent:
		default:
		}
		return
	}
	cp := intent
	rec.pendingCancel = &cp
}

// FailNotStarted records a pre-spawn rejection (e.g. EXEC_CWD_MISSING), closes doneCh,
// and releases the single activity slot.
func (e *ExecSession) FailNotStarted(errorCode string) daemonv1.ExecState {
	var wire daemonv1.ExecState
	e.sm.withLock(func(now time.Time) context.CancelFunc {
		t := now.UTC()
		clean := true
		e.rec.status = daemonv1.ExecStatusNotStarted
		e.rec.reapClean = &clean
		e.rec.finishedAt = &t
		e.rec.errorCode = errorCode
		close(e.rec.doneCh)
		wire = e.rec.toWire()
		return nil
	})
	e.release()
	return wire
}

// LinearizeSpawn checks under the short lock whether cancel, stop, sandbox deadline,
// or command effectiveDeadline already fired before execve. If so, it finalizes the
// exec without spawning, releases activeOp, and returns (false, finalState). Otherwise
// it sets spawning=true (status stays "starting") and returns (true, zero).
func (e *ExecSession) LinearizeSpawn() (proceed bool, terminalState daemonv1.ExecState) {
	var aborted bool
	e.sm.withLock(func(now time.Time) context.CancelFunc {
		cancelPending := e.sm.checkDeadlineLocked(now)
		if e.rec.pendingCancel == nil && !now.Before(e.rec.effectiveDeadline) {
			termBy := daemonv1.TerminatedByExecTimeout
			if !now.Before(e.sm.deadlineAt) {
				termBy = daemonv1.TerminatedBySandboxDeadline
			}
			e.rec.pendingCancel = &execCancelIntent{
				terminatedBy: termBy,
				timedOut:     true,
				grace:        time.Duration(daemonv1.DefaultGraceSeconds) * time.Second,
			}
		}
		if e.rec.pendingCancel != nil {
			intent := *e.rec.pendingCancel
			t := now.UTC()
			clean := true
			if intent.timedOut {
				e.rec.status = daemonv1.ExecStatusTimedOut
				e.rec.timedOut = true
			} else {
				e.rec.status = daemonv1.ExecStatusCancelled
				e.rec.timedOut = false
			}
			e.rec.terminatedBy = intent.terminatedBy
			e.rec.reapClean = &clean
			e.rec.startedAt = nil
			e.rec.finishedAt = &t
			close(e.rec.doneCh)
			terminalState = e.rec.toWire()
			aborted = true
			return cancelPending
		}
		e.rec.spawning = true
		proceed = true
		return cancelPending
	})
	if aborted {
		e.release()
	}
	return proceed, terminalState
}

// FailSpawn atomically finalizes an exec whose execve failed with status=failed,
// errorCode=EXEC_SPAWN_FAILED, reapClean=true, and releases activeOp.
func (e *ExecSession) FailSpawn() daemonv1.ExecState {
	var wire daemonv1.ExecState
	e.sm.withLock(func(now time.Time) context.CancelFunc {
		t := now.UTC()
		clean := true
		e.rec.spawning = false
		e.rec.status = daemonv1.ExecStatusFailed
		e.rec.errorCode = daemonv1.ErrCodeExecSpawnFailed
		e.rec.reapClean = &clean
		e.rec.startedAt = nil
		e.rec.finishedAt = &t
		close(e.rec.doneCh)
		wire = e.rec.toWire()
		return nil
	})
	e.release()
	return wire
}

// CompleteSpawn publishes pgid and transitions status starting -> running atomically.
// If a cancel/stop/deadline arrived while spawning==true, it returns that pendingCancel
// to the sole runner goroutine and marks cancelSent=true so the runner terminates pgid
// immediately without losing the cancel or releasing activeOp early.
func (e *ExecSession) CompleteSpawn(pgid int) (ackState daemonv1.ExecState, immediateCancel *execCancelIntent) {
	e.sm.withLock(func(now time.Time) context.CancelFunc {
		cancelPending := e.sm.checkDeadlineLocked(now)
		t := now.UTC()
		e.rec.spawning = false
		e.rec.pgid = pgid
		e.rec.startedAt = &t
		e.rec.status = daemonv1.ExecStatusRunning
		if e.rec.pendingCancel == nil && !now.Before(e.rec.effectiveDeadline) {
			termBy := daemonv1.TerminatedByExecTimeout
			if !now.Before(e.sm.deadlineAt) {
				termBy = daemonv1.TerminatedBySandboxDeadline
			}
			e.rec.pendingCancel = &execCancelIntent{
				terminatedBy: termBy,
				timedOut:     true,
				grace:        time.Duration(daemonv1.DefaultGraceSeconds) * time.Second,
			}
		}
		if e.rec.pendingCancel != nil {
			cp := *e.rec.pendingCancel
			immediateCancel = &cp
			e.rec.cancelSent = true
		}
		ackState = e.rec.toWire()
		return cancelPending
	})
	return ackState, immediateCancel
}

// ExecOutcome captures the sole runner's finalized process/reap outcome.
type ExecOutcome struct {
	Status       string
	ExitCode     *int
	Signal       *int
	TimedOut     bool
	TerminatedBy string
	ReapClean    bool
	ErrorCode    string
}

// Finish atomically commits the terminal ExecOutcome after pipes are drained and
// reaping completes, marks daemon unhealthy if !ReapClean, closes doneCh, and
// releases the single activity slot (resetting idleSince).
func (e *ExecSession) Finish(out ExecOutcome) {
	e.sm.withLock(func(now time.Time) context.CancelFunc {
		t := now.UTC()
		clean := out.ReapClean
		e.rec.status = out.Status
		e.rec.exitCode = out.ExitCode
		e.rec.signal = out.Signal
		e.rec.timedOut = out.TimedOut
		e.rec.terminatedBy = out.TerminatedBy
		e.rec.reapClean = &clean
		e.rec.finishedAt = &t
		e.rec.errorCode = out.ErrorCode
		if !out.ReapClean && e.sm.shutdown == nil && (e.sm.lifecycle == daemonv1.LifecycleRunning || e.sm.lifecycle == daemonv1.LifecycleIdleFenced) {
			reason := daemonv1.FenceReasonDaemonUnhealthy
			e.sm.lifecycle = daemonv1.LifecycleUnhealthy
			e.sm.fencedAt = &t
			e.sm.fenceReason = &reason
		}
		close(e.rec.doneCh)
		return nil
	})
	e.release()
}

// ListExecs returns a read-only metadata snapshot of all in-memory exec records
// (bounded by ExecMaxPerSandbox = 256). Never resets idleSince.
func (s *StateMachine) ListExecs() daemonv1.ExecListResponse {
	var items []daemonv1.ExecState
	s.withLock(func(now time.Time) context.CancelFunc {
		cancel := s.checkDeadlineLocked(now)
		items = make([]daemonv1.ExecState, 0, len(s.execs))
		for _, rec := range s.execs {
			items = append(items, rec.toWire())
		}
		return cancel
	})
	return daemonv1.ExecListResponse{Items: items}
}

// GetExec performs a read-only in-memory lookup of execID. Never resets idleSince.
func (s *StateMachine) GetExec(execID string) (daemonv1.ExecState, <-chan struct{}, *daemonv1.ErrorResponse, int) {
	var (
		wire    daemonv1.ExecState
		doneCh  <-chan struct{}
		errResp *daemonv1.ErrorResponse
		code    = http.StatusOK
	)
	s.withLock(func(now time.Time) context.CancelFunc {
		cancel := s.checkDeadlineLocked(now)
		rec, ok := s.execs[execID]
		if !ok {
			errResp = &daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeExecNotFound,
				Message: "exec ID not found",
			}
			code = http.StatusNotFound
			return cancel
		}
		wire = rec.toWire()
		doneCh = rec.doneCh
		return cancel
	})
	return wire, doneCh, errResp, code
}

// GetExecLogHandle returns the log stream handle and terminal flag for execID without resetting idleSince.
func (s *StateMachine) GetExecLogHandle(execID, streamName string) (*execLogStream, bool, *daemonv1.ErrorResponse, int) {
	var (
		stream   *execLogStream
		terminal bool
		errResp  *daemonv1.ErrorResponse
		code     = http.StatusOK
	)
	s.withLock(func(now time.Time) context.CancelFunc {
		cancel := s.checkDeadlineLocked(now)
		rec, ok := s.execs[execID]
		if !ok {
			errResp = &daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeExecNotFound,
				Message: "exec ID not found",
			}
			code = http.StatusNotFound
			return cancel
		}
		if streamName == daemonv1.LogStreamStdout {
			stream = rec.stdout
		} else {
			stream = rec.stderr
		}
		terminal = daemonv1.IsTerminalDaemonExecStatus(rec.status)
		return cancel
	})
	return stream, terminal, errResp, code
}

// FenceExecAbsent atomically checks whether execID exists; if absent, records an
// in-memory rejection tombstone so no late POST /v1/execs can penetrate.
// Never resets idleSince.
func (s *StateMachine) FenceExecAbsent(execID string) daemonv1.ExecFenceAbsentResponse {
	var resp daemonv1.ExecFenceAbsentResponse
	s.withLock(func(now time.Time) context.CancelFunc {
		cancel := s.checkDeadlineLocked(now)
		if rec, ok := s.execs[execID]; ok {
			w := rec.toWire()
			resp = daemonv1.ExecFenceAbsentResponse{
				Existed: true,
				Fenced:  false,
				Exec:    &w,
			}
			return cancel
		}
		s.fencedExecs[execID] = struct{}{}
		resp = daemonv1.ExecFenceAbsentResponse{
			Existed: false,
			Fenced:  true,
			Exec:    nil,
		}
		return cancel
	})
	return resp
}

// KillExec requests termination of execID without resetting grace period or overwriting
// an existing cancellation/timeout reason. Returns 200 OK if already terminal, 202 Accepted
// if in-flight (starting or running), or 404 EXEC_NOT_FOUND.
func (s *StateMachine) KillExec(execID string, grace time.Duration) (daemonv1.ExecState, *daemonv1.ErrorResponse, int) {
	var (
		wire    daemonv1.ExecState
		errResp *daemonv1.ErrorResponse
		code    = http.StatusOK
	)
	s.withLock(func(now time.Time) context.CancelFunc {
		cancel := s.checkDeadlineLocked(now)
		rec, ok := s.execs[execID]
		if !ok {
			errResp = &daemonv1.ErrorResponse{
				Code:    daemonv1.ErrCodeExecNotFound,
				Message: "exec ID not found",
			}
			code = http.StatusNotFound
			return cancel
		}
		if daemonv1.IsTerminalDaemonExecStatus(rec.status) {
			wire = rec.toWire()
			code = http.StatusOK
			return cancel
		}
		s.requestExecCancelLocked(rec, execCancelIntent{
			terminatedBy: daemonv1.TerminatedByCallerKill,
			timedOut:     false,
			grace:        grace,
		})
		wire = rec.toWire()
		code = http.StatusAccepted
		return cancel
	})
	return wire, errResp, code
}
