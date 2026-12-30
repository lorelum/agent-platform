package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

const (
	ExecStatusStarting   = daemonv1.ExecStatusStarting
	ExecStatusRunning    = daemonv1.ExecStatusRunning
	ExecStatusSucceeded  = daemonv1.ExecStatusSucceeded
	ExecStatusFailed     = daemonv1.ExecStatusFailed
	ExecStatusTimedOut   = daemonv1.ExecStatusTimedOut
	ExecStatusCancelled  = daemonv1.ExecStatusCancelled
	ExecStatusNotStarted = daemonv1.ExecStatusNotStarted
	ExecStatusUnknown    = "unknown"
	ExecStatusLost       = "lost"

	DefaultExecConvergeGrace   = 30 * time.Second
	DefaultExecSubmitTimeout   = time.Duration(daemonv1.ExecSubmitTimeoutSeconds) * time.Second
	terminatingExecProbeBudget = 5 * time.Second
)

var (
	ErrInjectGatewayDisallowed = errors.New("sandbox injectGateway is disallowed for this sandbox network mode")
	ErrExecCwdMissing          = errors.New("sandbox exec working directory does not exist")
	ErrExecLimitReached        = errors.New("sandbox exec limit reached")
	ErrLogOffsetOutOfRange     = errors.New("sandbox log offset out of range")
)

// IsTerminalExecStatus reports whether s is an irreversible CP exec terminal status.
func IsTerminalExecStatus(s string) bool {
	switch s {
	case ExecStatusSucceeded, ExecStatusFailed, ExecStatusTimedOut,
		ExecStatusCancelled, ExecStatusNotStarted, ExecStatusLost:
		return true
	default:
		return false
	}
}

// ExecRecord is the minimal persistent exec intent and observed fact stored in SQLite.
// It NEVER stores argv, env, stdin, log bodies, or raw error text.
type ExecRecord struct {
	ExecID              string
	SandboxID           string
	CallerID            string
	OpKey               string
	RequestFingerprint  string
	Cwd                 string
	TimeoutSeconds      int
	InjectGateway       bool
	Status              string
	Source              string
	ExitCode            *int
	Signal              *int
	TimedOut            bool
	TerminatedBy        string
	StdoutBytes         int64
	StdoutRetainedBytes int64
	StdoutTruncated     bool
	StderrBytes         int64
	StderrRetainedBytes int64
	StderrTruncated     bool
	ReapClean           *bool
	DispatchConfirmed   bool
	ConvergeDeadlineAt  string
	CreatedAt           string
	StartedAt           string
	FinishedAt          string
	ErrorCode           string
	UpdatedAt           string
}

// ExecView is the public HTTP JSON view for Exec operations (A5).
type ExecView struct {
	ExecID              string  `json:"execId"`
	SandboxID           string  `json:"sandboxId"`
	OpKey               string  `json:"opKey"`
	RequestFingerprint  string  `json:"requestFingerprint"`
	Cwd                 string  `json:"cwd"`
	TimeoutSeconds      int     `json:"timeoutSeconds"`
	InjectGateway       bool    `json:"injectGateway"`
	Status              string  `json:"status"`
	Source              string  `json:"source"`
	ExitCode            *int    `json:"exitCode"`
	Signal              *int    `json:"signal"`
	TimedOut            bool    `json:"timedOut"`
	TerminatedBy        *string `json:"terminatedBy"`
	StdoutBytes         int64   `json:"stdoutBytes"`
	StdoutRetainedBytes int64   `json:"stdoutRetainedBytes"`
	StdoutTruncated     bool    `json:"stdoutTruncated"`
	StderrBytes         int64   `json:"stderrBytes"`
	StderrRetainedBytes int64   `json:"stderrRetainedBytes"`
	StderrTruncated     bool    `json:"stderrTruncated"`
	ReapClean           *bool   `json:"reapClean"`
	CreatedAt           string  `json:"createdAt"`
	StartedAt           *string `json:"startedAt"`
	FinishedAt          *string `json:"finishedAt"`
	ErrorCode           *string `json:"errorCode"`
	ContentAvailable    bool    `json:"contentAvailable"`
	WaitTimedOut        bool    `json:"waitTimedOut"`
}

// ToView projects a stored ExecRecord alongside real-time contentAvailable and waitTimedOut.
func (e ExecRecord) ToView(contentAvailable, waitTimedOut bool) ExecView {
	var exitCode *int
	if e.ExitCode != nil {
		v := *e.ExitCode
		exitCode = &v
	}
	var sig *int
	if e.Signal != nil {
		v := *e.Signal
		sig = &v
	}
	var reapClean *bool
	if e.ReapClean != nil {
		v := *e.ReapClean
		reapClean = &v
	}
	src := e.Source
	if src == "" {
		src = daemonv1.SourceSandbox
	}
	return ExecView{
		ExecID:              e.ExecID,
		SandboxID:           e.SandboxID,
		OpKey:               e.OpKey,
		RequestFingerprint:  e.RequestFingerprint,
		Cwd:                 e.Cwd,
		TimeoutSeconds:      e.TimeoutSeconds,
		InjectGateway:       e.InjectGateway,
		Status:              e.Status,
		Source:              src,
		ExitCode:            exitCode,
		Signal:              sig,
		TimedOut:            e.TimedOut,
		TerminatedBy:        strPtrOrNil(e.TerminatedBy),
		StdoutBytes:         e.StdoutBytes,
		StdoutRetainedBytes: e.StdoutRetainedBytes,
		StdoutTruncated:     e.StdoutTruncated,
		StderrBytes:         e.StderrBytes,
		StderrRetainedBytes: e.StderrRetainedBytes,
		StderrTruncated:     e.StderrTruncated,
		ReapClean:           reapClean,
		CreatedAt:           e.CreatedAt,
		StartedAt:           strPtrOrNil(e.StartedAt),
		FinishedAt:          strPtrOrNil(e.FinishedAt),
		ErrorCode:           strPtrOrNil(e.ErrorCode),
		ContentAvailable:    contentAvailable,
		WaitTimedOut:        waitTimedOut,
	}
}

// ExecLogSlice holds a verified binary log slice returned from the daemon.
type ExecLogSlice struct {
	Stream       string
	Offset       int64
	NextOffset   int64
	TotalBytes   int64
	EmittedBytes int64
	Truncated    bool
	EOF          bool
	SliceSHA256  string
	Source       string
	Data         []byte
}

// ExecRequest is the parsed public POST /v1/sandboxes/{sandboxId}/execs payload.
type ExecRequest struct {
	Argv           []string
	Cwd            *string
	Env            map[string]string
	StdinBase64    string
	TimeoutSeconds *int
	InjectGateway  *bool
}

// BeginExecParams carries validated inputs for atomic SQLite exec admission.
type BeginExecParams struct {
	CallerID              string
	SandboxID             string
	OpKey                 string
	ExecID                string
	Argv                  []string
	Cwd                   *string
	Env                   map[string]string
	StdinSHA256           string
	TimeoutSeconds        int
	InjectGateway         bool
	MaxExecTimeoutSeconds int
	ValidateGatewayInject func(Sandbox, CallerPolicy) error
	Now                   time.Time
}

// BeginExecResult reports either a same-key idempotent replay or a newly reserved starting row.
type BeginExecResult struct {
	Sandbox Sandbox
	Exec    ExecRecord
	Replay  bool
}

// canonicalExecPayload defines keys in strict ascending Unicode code point order.
type canonicalExecPayload struct {
	Argv           []string          `json:"argv"`
	Cwd            string            `json:"cwd"`
	Env            map[string]string `json:"env"`
	InjectGateway  bool              `json:"injectGateway"`
	StdinSHA256    string            `json:"stdinSha256"`
	TimeoutSeconds int               `json:"timeoutSeconds"`
}

// ComputeExecFingerprint computes "sha256:" + lowerHex(SHA256(canonicalUTF8JSON))
// covering defaulted argv, cwd, env, injectGateway, stdinSha256, and timeoutSeconds.
func ComputeExecFingerprint(argv []string, cwd string, env map[string]string, stdinSHA256 string, timeoutSeconds int, injectGateway bool) (string, error) {
	if env == nil {
		env = map[string]string{}
	}
	payload := canonicalExecPayload{
		Argv:           argv,
		Cwd:            cwd,
		Env:            env,
		InjectGateway:  injectGateway,
		StdinSHA256:    stdinSHA256,
		TimeoutSeconds: timeoutSeconds,
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return "", fmt.Errorf("encode canonical exec payload: %w", err)
	}
	canonical := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	sum := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// VerifyExecOwnership checks whether (sandboxId, execId) exists and belongs to callerID
// (pure SQLite read, zero side effects) so 404 SANDBOX_NOT_FOUND precedes param validation.
func (s *Service) VerifyExecOwnership(ctx context.Context, callerID, sandboxID, execID string) error {
	_, _, err := s.store.GetSandboxExecByID(ctx, callerID, sandboxID, execID)
	return err
}

// SubmitExec validates, idempotently admits, and synchronously submits an Exec to
// the K8s-verified original Pod UID daemon (10s acceptance budget).
func (s *Service) SubmitExec(ctx context.Context, callerID, sandboxID, opKey string, req ExecRequest) (ExecView, bool, error) {
	if !IsValidKey(opKey) {
		return ExecView{}, false, invalidArg("invalid Idempotency-Key")
	}
	if err := daemonv1.ValidateExecArgv(req.Argv); err != nil {
		return ExecView{}, false, invalidArg(err.Error())
	}
	if req.Cwd != nil {
		norm, err := daemonv1.NormalizeExecCwd(*req.Cwd)
		if err != nil {
			return ExecView{}, false, invalidArg(err.Error())
		}
		req.Cwd = &norm
	}
	if err := daemonv1.ValidateExecEnv(req.Env); err != nil {
		return ExecView{}, false, invalidArg(err.Error())
	}
	_, stdinSHA, err := daemonv1.DecodeExecStdinBase64(req.StdinBase64)
	if err != nil {
		return ExecView{}, false, invalidArg(err.Error())
	}
	timeoutSec := daemonv1.ExecDefaultTimeoutSeconds
	if req.TimeoutSeconds != nil {
		timeoutSec = *req.TimeoutSeconds
		if timeoutSec < daemonv1.ExecMinTimeoutSeconds || timeoutSec > daemonv1.ExecMaxTimeoutSeconds {
			return ExecView{}, false, invalidArg("timeoutSeconds out of range")
		}
	}
	injectGateway := false
	if req.InjectGateway != nil {
		injectGateway = *req.InjectGateway
	}

	// Register unique execID in activeAttempts BEFORE BeginSandboxExec so background
	// recovery never treats an active in-flight dispatch as an orphaned starting row.
	execID := newSandboxID()
	s.markAttemptActive(execID)
	needsReconcile := false
	defer func() {
		s.unmarkAttemptActive(execID)
		if needsReconcile {
			s.nudge()
		}
	}()

	begin, err := s.store.BeginSandboxExec(ctx, BeginExecParams{
		CallerID:              callerID,
		SandboxID:             sandboxID,
		OpKey:                 opKey,
		ExecID:                execID,
		Argv:                  req.Argv,
		Cwd:                   req.Cwd,
		Env:                   req.Env,
		StdinSHA256:           stdinSHA,
		TimeoutSeconds:        timeoutSec,
		InjectGateway:         injectGateway,
		MaxExecTimeoutSeconds: s.timeLimits.MaxExecTimeoutSeconds,
		ValidateGatewayInject: func(sb Sandbox, caller CallerPolicy) error {
			_, err := s.checkGrant(caller, &sb)
			return err
		},
		Now: s.now(),
	})
	if err != nil {
		return ExecView{}, false, err
	}
	if begin.Replay {
		return begin.Exec.ToView(begin.Sandbox.State == StateReady, false), false, nil
	}

	sbDeadline, err := parseTimestamp(begin.Sandbox.DeadlineAt)
	if err != nil {
		needsReconcile = true
		s.fenceExecDetached(sandboxID, execID)
		return ExecView{}, false, ErrOperationUnknown
	}
	now := s.now()
	effDeadline := now.Add(time.Duration(timeoutSec) * time.Second)
	if sbDeadline.Before(effDeadline) {
		effDeadline = sbDeadline
	}
	if !now.Before(effDeadline) {
		rolledBack, rbErr := s.rollbackExecDetached(sandboxID, execID)
		if rbErr != nil || !rolledBack {
			needsReconcile = true
			s.fenceExecDetached(sandboxID, execID)
			return ExecView{}, false, ErrOperationUnknown
		}
		return ExecView{}, false, ErrInvalidState
	}

	// Bound acceptance to 10s without aborting mid-flight receipt persistence on brief
	// client disconnect; already-canceled ctx before submit is respected cleanly.
	if ctx.Err() != nil {
		rolledBack, rbErr := s.rollbackExecDetached(sandboxID, execID)
		if rbErr != nil || !rolledBack {
			needsReconcile = true
			s.fenceExecDetached(sandboxID, execID)
			return ExecView{}, false, ErrOperationUnknown
		}
		return ExecView{}, false, ctx.Err()
	}
	submitCtx, cancelSubmit := context.WithTimeout(context.WithoutCancel(ctx), DefaultExecSubmitTimeout)
	defer cancelSubmit()

	var gwCreds *GatewayExecCredentials
	if begin.Exec.InjectGateway {
		if !daemonv1.NetworkRequiresGateway(begin.Sandbox.Network) || begin.Sandbox.SecretUID == "" || begin.Sandbox.GatewayTokenSHA256 == "" {
			if rolledBack, rbErr := s.rollbackExecDetached(sandboxID, execID); rbErr == nil && rolledBack {
				return ExecView{}, false, ErrInjectGatewayDisallowed
			}
			needsReconcile = true
			s.fenceExecDetached(sandboxID, execID)
			return ExecView{}, false, ErrOperationUnknown
		}
		tok, tokErr := s.runtime.ReadSecretGatewayToken(
			submitCtx,
			begin.Sandbox.ID,
			begin.Sandbox.SecretUID,
			begin.Sandbox.CreationID,
			begin.Sandbox.GatewayTokenSHA256,
		)
		if tokErr != nil {
			if rolledBack, rbErr := s.rollbackExecDetached(sandboxID, execID); rbErr == nil && rolledBack {
				if errors.Is(tokErr, ErrRuntimeSecretInvalid) {
					return ExecView{}, false, ErrInvalidState
				}
				return ExecView{}, false, ErrUnavailable
			}
			needsReconcile = true
			s.fenceExecDetached(sandboxID, execID)
			return ExecView{}, false, ErrOperationUnknown
		}
		if _, err := s.authorizeExistingNetwork(submitCtx, &begin.Sandbox); err != nil {
			if rolledBack, rbErr := s.rollbackExecDetached(sandboxID, execID); rbErr == nil && rolledBack {
				return ExecView{}, false, err
			}
			needsReconcile = true
			s.fenceExecDetached(sandboxID, execID)
			return ExecView{}, false, ErrOperationUnknown
		}
		gwCreds = &GatewayExecCredentials{
			URL:   daemonv1.GatewayExecURL,
			Token: tok,
		}
	}

	envCopy := cloneStringMap(req.Env)
	wireState, _, submitErr := s.runtime.SubmitExec(submitCtx, begin.Sandbox.ID, begin.Sandbox.PodUID, daemonv1.ExecRequest{
		ExecID:              execID,
		OpKey:               opKey,
		RequestFingerprint:  begin.Exec.RequestFingerprint,
		Argv:                req.Argv,
		Cwd:                 begin.Exec.Cwd,
		Env:                 envCopy,
		StdinBase64:         req.StdinBase64,
		EffectiveDeadlineAt: daemonv1.FormatTimestampNano(effDeadline),
		InjectGateway:       begin.Exec.InjectGateway,
	}, gwCreds)
	if submitErr != nil {
		return s.handleExecDispatchError(sandboxID, execID, submitErr, &needsReconcile)
	}
	if !matchesExecIdentity(wireState, begin.Exec) {
		needsReconcile = true
		s.fenceExecDetached(sandboxID, execID)
		return ExecView{}, false, ErrOperationUnknown
	}

	persistCtx, cancelPersist := context.WithTimeout(context.Background(), detachedPersistTimeout)
	defer cancelPersist()
	stored, _, err := s.store.ApplyObservedExecState(persistCtx, sandboxID, execID, wireState, false, s.now())
	if err != nil {
		s.logger.Error("persist accepted sandbox exec failed; fencing for background reconciliation", "sandbox_id", sandboxID, "exec_id", execID)
		needsReconcile = true
		s.fenceExecDetached(sandboxID, execID)
		return ExecView{}, false, ErrOperationUnknown
	}

	contentAvail := true
	if sb, getErr := s.store.GetSandboxInternal(persistCtx, sandboxID); getErr == nil {
		contentAvail = sb.State == StateReady
	}
	// Nudge background reconciler so any earlier unpolled active execs can be synced promptly.
	s.nudge()
	return stored.ToView(contentAvail, false), true, nil
}

func (s *Service) handleExecDispatchError(sandboxID, execID string, err error, needsReconcile *bool) (ExecView, bool, error) {
	var apiErr *DaemonAPIError
	switch {
	case errors.Is(err, ErrRuntimePreDialFailed):
		result := ErrUnavailable
		if errors.Is(err, ErrRuntimePodNotFound) || errors.Is(err, ErrRuntimePodNotRunning) ||
			errors.Is(err, ErrRuntimePodUIDMismatch) || errors.Is(err, ErrRuntimeOwnershipMismatch) {
			result = ErrInvalidState
		}
		if rolledBack, rbErr := s.rollbackExecDetached(sandboxID, execID); rbErr == nil && rolledBack {
			return ExecView{}, false, result
		}
	case errors.As(err, &apiErr):
		switch apiErr.Body.Code {
		case daemonv1.ErrCodeBusy:
			if rolledBack, rbErr := s.rollbackExecDetached(sandboxID, execID); rbErr == nil && rolledBack {
				return ExecView{}, false, ErrBusy
			}
		case daemonv1.ErrCodeExecLimitReached:
			if rolledBack, rbErr := s.rollbackExecDetached(sandboxID, execID); rbErr == nil && rolledBack {
				return ExecView{}, false, ErrExecLimitReached
			}
		case daemonv1.ErrCodeInjectGatewayDisallowed:
			if rolledBack, rbErr := s.rollbackExecDetached(sandboxID, execID); rbErr == nil && rolledBack {
				return ExecView{}, false, ErrInjectGatewayDisallowed
			}
		case daemonv1.ErrCodeIdleFenced, daemonv1.ErrCodeStopping, daemonv1.ErrCodeDeadlineExpired, daemonv1.ErrCodeDaemonUnhealthy:
			if rolledBack, rbErr := s.rollbackExecDetached(sandboxID, execID); rbErr == nil && rolledBack {
				return ExecView{}, false, ErrInvalidState
			}
		case daemonv1.ErrCodeExecCwdMissing:
			if _, applied, mErr := s.markExecNotStartedDetached(sandboxID, execID, daemonv1.ErrCodeExecCwdMissing, false); mErr == nil && applied {
				return ExecView{}, false, ErrExecCwdMissing
			}
		}
	}

	// Unconfirmed disconnect, timeout, TLS/identity invalid, older daemon 404, or
	// unrecognized error: NEVER guess failed, NEVER rollback, NEVER replay.
	*needsReconcile = true
	s.fenceExecDetached(sandboxID, execID)
	if errors.Is(err, ErrRuntimeDaemonTimeout) {
		return ExecView{}, false, ErrOperationUnknownTimeout
	}
	return ExecView{}, false, ErrOperationUnknown
}

// GetExecByKey performs a pure SQLite read-only lookup of (callerID, sandboxID, opKey).
// Never contacts daemon, never triggers dispatch, never renews idleTimeout.
func (s *Service) GetExecByKey(ctx context.Context, callerID, sandboxID, opKey string) (ExecView, error) {
	rec, sb, err := s.store.GetSandboxExecByKey(ctx, callerID, sandboxID, opKey)
	if err != nil {
		return ExecView{}, err
	}
	return rec.ToView(sb.State == StateReady, false), nil
}

type ExecPage struct {
	Items      []ExecView `json:"items"`
	NextCursor *string    `json:"nextCursor"`
}

// ListExecs reads persisted facts only, including unknown outcomes and retained history.
func (s *Service) ListExecs(ctx context.Context, callerID, sandboxID string, limit int, cursor string) (ExecPage, error) {
	sb, err := s.store.GetSandbox(ctx, callerID, sandboxID)
	if err != nil {
		return ExecPage{}, err
	}
	records, next, err := s.store.ListSandboxExecs(ctx, callerID, sandboxID, limit, cursor)
	if err != nil {
		return ExecPage{}, err
	}
	page := ExecPage{Items: make([]ExecView, len(records)), NextCursor: strPtrOrNil(next)}
	for i, record := range records {
		page.Items[i] = record.ToView(sb.State == StateReady, false)
	}
	return page, nil
}

// GetExec queries an exec by ID with optional bounded waitMs (0..30000).
// Holds NO SQLite transaction or external lock while waiting, never renews idleTimeout,
// and client disconnect NEVER kills the remote process.
func (s *Service) GetExec(ctx context.Context, callerID, sandboxID, execID string, waitMs int) (ExecView, error) {
	if waitMs < 0 || waitMs > daemonv1.ExecMaxWaitMs {
		return ExecView{}, invalidArg("waitMs must be between 0 and 30000")
	}
	rec, sb, err := s.store.GetSandboxExecByID(ctx, callerID, sandboxID, execID)
	if err != nil {
		return ExecView{}, err
	}
	if IsTerminalExecStatus(rec.Status) || sb.State != StateReady || !rec.DispatchConfirmed || rec.Status == ExecStatusUnknown {
		return rec.ToView(sb.State == StateReady, false), nil
	}

	// Confirmed non-terminal exec on a ready sandbox: query daemon (with optional waitMs)
	// without holding any SQLite transaction. Never fabricate waitTimedOut on RPC errors
	// and never synthesize an unpersisted fallback view if SQLite persistence fails.
	state, getErr := s.runtime.GetExec(ctx, sb.ID, sb.PodUID, execID, waitMs, false)
	if getErr != nil {
		if ctx.Err() != nil {
			return ExecView{}, ctx.Err()
		}
		if errors.Is(getErr, ErrRuntimePodNotFound) || errors.Is(getErr, ErrRuntimePodNotRunning) {
			// If reconciler already finalized the sandbox or exec, return stored facts;
			// otherwise report 503 unavailable without prematurely mutating status to lost.
			if latest, latestSB, rErr := s.store.GetSandboxExecByID(ctx, callerID, sandboxID, execID); rErr == nil {
				if IsTerminalExecStatus(latest.Status) || IsTerminalState(latestSB.State) {
					return latest.ToView(latestSB.State == StateReady, false), nil
				}
			}
			return ExecView{}, ErrUnavailable
		}
		if errors.Is(getErr, ErrRuntimeDaemonTimeout) {
			return ExecView{}, ErrOperationUnknownTimeout
		}
		return ExecView{}, ErrUnavailable
	}
	if !matchesExecIdentity(state, rec) {
		return ExecView{}, ErrUnavailable
	}

	persistCtx, cancelPersist := context.WithTimeout(context.Background(), detachedPersistTimeout)
	defer cancelPersist()
	updated, _, applyErr := s.store.ApplyObservedExecState(persistCtx, sb.ID, execID, state, false, s.now())
	if applyErr != nil {
		s.logger.Error("persist observed exec state on GET failed", "sandbox_id", sb.ID, "exec_id", execID, "err", applyErr)
		if errors.Is(applyErr, ErrRuntimeIdentityInvalid) {
			return ExecView{}, ErrUnavailable
		}
		return ExecView{}, applyErr
	}

	contentAvail := sb.State == StateReady
	if curSB, err := s.store.GetSandboxInternal(persistCtx, sb.ID); err == nil {
		contentAvail = curSB.State == StateReady
	}
	return updated.ToView(contentAvail, waitMs > 0 && !IsTerminalExecStatus(updated.Status)), nil
}

// KillExec requests termination of an in-flight exec without destroying the sandbox.
// Returns 200 OK if already terminal, 202 Accepted if in-flight.
func (s *Service) KillExec(ctx context.Context, callerID, sandboxID, execID string, graceSec int) (ExecView, int, error) {
	if graceSec < daemonv1.MinGracePeriodSeconds || graceSec > daemonv1.MaxGracePeriodSeconds {
		return ExecView{}, 0, invalidArg("gracePeriodSeconds must be between 0 and 10")
	}
	rec, sb, err := s.store.GetSandboxExecByID(ctx, callerID, sandboxID, execID)
	if err != nil {
		return ExecView{}, 0, err
	}
	if IsTerminalExecStatus(rec.Status) {
		return rec.ToView(sb.State == StateReady, false), http.StatusOK, nil
	}
	if sb.State != StateReady {
		return ExecView{}, 0, ErrInvalidState
	}

	var convergeAt time.Time
	if !rec.DispatchConfirmed {
		deadline, err := parseTimestamp(sb.DeadlineAt)
		convergeAt = s.execConvergeDeadline(rec, deadline)
		if err != nil || !s.now().Before(convergeAt) {
			s.nudge()
			return ExecView{}, 0, ErrInvalidState
		}
	}

	state, status, killErr := s.runtime.KillExec(ctx, sb.ID, sb.PodUID, execID, graceSec)
	if killErr != nil {
		var apiErr *DaemonAPIError
		if errors.As(killErr, &apiErr) {
			switch apiErr.Body.Code {
			case daemonv1.ErrCodeExecNotFound:
				return ExecView{}, 0, ErrInvalidState
			case daemonv1.ErrCodeIdleFenced, daemonv1.ErrCodeStopping, daemonv1.ErrCodeDeadlineExpired, daemonv1.ErrCodeDaemonUnhealthy:
				return ExecView{}, 0, ErrInvalidState
			}
		}
		if errors.Is(killErr, ErrRuntimePodNotFound) || errors.Is(killErr, ErrRuntimePodNotRunning) {
			return ExecView{}, 0, ErrInvalidState
		}
		if errors.Is(killErr, ErrRuntimeDaemonTimeout) {
			return ExecView{}, 0, ErrOperationUnknownTimeout
		}
		return ExecView{}, 0, ErrUnavailable
	}
	if !matchesExecIdentity(state, rec) {
		return ExecView{}, 0, ErrUnavailable
	}

	persistCtx, cancelPersist := context.WithTimeout(context.Background(), detachedPersistTimeout)
	defer cancelPersist()
	now := s.now()
	if !rec.DispatchConfirmed && !now.Before(convergeAt) {
		s.nudge()
		return ExecView{}, 0, ErrInvalidState
	}
	updated, _, applyErr := s.store.ApplyObservedExecState(persistCtx, sb.ID, execID, state, !rec.DispatchConfirmed, now)
	if errors.Is(applyErr, ErrInvalidState) {
		s.nudge()
		return ExecView{}, 0, ErrInvalidState
	}
	if applyErr != nil {
		s.logger.Error("persist observed exec state on kill failed", "sandbox_id", sb.ID, "exec_id", execID, "err", applyErr)
		if errors.Is(applyErr, ErrRuntimeIdentityInvalid) {
			return ExecView{}, 0, ErrUnavailable
		}
		return ExecView{}, 0, applyErr
	}
	if IsTerminalExecStatus(updated.Status) {
		return updated.ToView(sb.State == StateReady, false), http.StatusOK, nil
	}
	return updated.ToView(sb.State == StateReady, false), status, nil
}

// ReadExecLogs fetches a bounded binary log slice from the live original Pod UID daemon.
func (s *Service) ReadExecLogs(ctx context.Context, callerID, sandboxID, execID, stream string, offset, maxBytes int64) (ExecLogSlice, error) {
	if !daemonv1.IsValidLogStream(stream) {
		return ExecLogSlice{}, invalidArg("stream must be stdout or stderr")
	}
	if offset < 0 {
		return ExecLogSlice{}, invalidArg("offset must be non-negative")
	}
	if maxBytes < 1 || maxBytes > daemonv1.LogMaxSliceBytes {
		return ExecLogSlice{}, invalidArg("maxBytes must be between 1 and 4194304")
	}
	rec, sb, err := s.store.GetSandboxExecByID(ctx, callerID, sandboxID, execID)
	if err != nil {
		return ExecLogSlice{}, err
	}
	if sb.State != StateReady {
		return ExecLogSlice{}, ErrContentUnavailable
	}
	if rec.Status == ExecStatusLost || (rec.Status == ExecStatusUnknown && !rec.DispatchConfirmed) {
		return ExecLogSlice{}, ErrContentUnavailable
	}

	slice, readErr := s.runtime.ReadExecLogs(ctx, sb.ID, sb.PodUID, execID, stream, offset, maxBytes)
	if readErr != nil {
		var apiErr *DaemonAPIError
		if errors.As(readErr, &apiErr) {
			switch apiErr.Body.Code {
			case daemonv1.ErrCodeLogOffsetOutOfRange:
				return ExecLogSlice{}, ErrLogOffsetOutOfRange
			case daemonv1.ErrCodeExecNotFound:
				return ExecLogSlice{}, ErrContentUnavailable
			case daemonv1.ErrCodeInvalidArgument:
				return ExecLogSlice{}, invalidArg("invalid log query")
			}
		}
		if errors.Is(readErr, ErrRuntimePodNotFound) || errors.Is(readErr, ErrRuntimePodNotRunning) {
			return ExecLogSlice{}, ErrContentUnavailable
		}
		if errors.Is(readErr, ErrRuntimeDaemonTimeout) {
			return ExecLogSlice{}, ErrOperationUnknownTimeout
		}
		return ExecLogSlice{}, ErrUnavailable
	}
	return slice, nil
}

// ---- Detached persistence helpers ----

func (s *Service) rollbackExecDetached(sandboxID, execID string) (bool, error) {
	pCtx, cancel := context.WithTimeout(context.Background(), detachedPersistTimeout)
	defer cancel()
	applied, err := s.store.RollbackStartingExec(pCtx, sandboxID, execID)
	if err != nil {
		s.logger.Error("rollback starting sandbox exec failed", "sandbox_id", sandboxID, "exec_id", execID, "err", err)
	}
	return applied, err
}

func (s *Service) markExecNotStartedDetached(sandboxID, execID, errorCode string, clearFence bool) (ExecRecord, bool, error) {
	pCtx, cancel := context.WithTimeout(context.Background(), detachedPersistTimeout)
	defer cancel()
	rec, applied, err := s.store.MarkExecNotStarted(pCtx, sandboxID, execID, errorCode, clearFence, s.now())
	if err != nil {
		s.logger.Error("mark sandbox exec not_started failed", "sandbox_id", sandboxID, "exec_id", execID, "err", err)
	}
	return rec, applied, err
}

func (s *Service) fenceExecDetached(sandboxID, execID string) {
	pCtx, cancel := context.WithTimeout(context.Background(), detachedPersistTimeout)
	defer cancel()
	if _, err := s.store.MarkExecUnknownAndFence(pCtx, sandboxID, execID, s.now()); err != nil {
		s.logger.Error("mark sandbox exec unknown and fence failed", "sandbox_id", sandboxID, "exec_id", execID, "err", err)
	}
}

// ---- Background & pre-delete exec reconciliation ----

func (s *Service) execConvergeDeadline(exec ExecRecord, sandboxDeadline time.Time) time.Time {
	if exec.ConvergeDeadlineAt != "" {
		if t, err := parseTimestamp(exec.ConvergeDeadlineAt); err == nil {
			if !sandboxDeadline.IsZero() && sandboxDeadline.Before(t) {
				return sandboxDeadline
			}
			return t
		}
	}
	ref, err := parseTimestamp(exec.UpdatedAt)
	if err != nil {
		return sandboxDeadline
	}
	converge := ref.Add(DefaultExecConvergeGrace)
	if !sandboxDeadline.IsZero() && sandboxDeadline.Before(converge) {
		return sandboxDeadline
	}
	return converge
}

func (s *Service) expirePendingExecIfDue(ctx context.Context, rec Sandbox, pending ExecRecord, sandboxDeadline time.Time, k8sErr bool) (expired bool, applied bool) {
	convergeAt := s.execConvergeDeadline(pending, sandboxDeadline)
	now := s.now()
	if now.Before(convergeAt) {
		return false, false
	}
	reason := ReasonWriteFenceTimeout
	if !sandboxDeadline.IsZero() && !now.Before(sandboxDeadline) {
		if k8sErr {
			reason = ""
		} else {
			reason = ReasonDeadlineExceeded
		}
	}
	applied, err := s.store.ExpirePendingExecAndTerminate(ctx, rec.ID, pending.ExecID, reason, now)
	if err != nil {
		s.logger.Error("expire pending sandbox exec and terminate failed", "sandbox_id", rec.ID, "exec_id", pending.ExecID, "err", err)
		return true, false
	}
	return true, applied
}

func (s *Service) checkPendingExecDeadlineOnK8sError(ctx context.Context, rec Sandbox, sandboxDeadline time.Time) bool {
	pending, ok, err := s.store.GetPendingUnconfirmedExec(ctx, rec.ID)
	if err != nil || !ok {
		return false
	}
	if expired, applied := s.expirePendingExecIfDue(ctx, rec, pending, sandboxDeadline, true); expired {
		return applied
	}
	if pending.Status == ExecStatusStarting && !s.isAttemptActive(pending.ExecID) {
		if _, err := s.store.MarkExecUnknownAndFence(ctx, rec.ID, pending.ExecID, s.now()); err != nil {
			s.logger.Error("promote orphaned starting exec on k8s error failed", "sandbox_id", rec.ID, "exec_id", pending.ExecID, "err", err)
		}
	}
	return false
}

// reconcilePendingExecOnReady reconciles an unconfirmed (dispatch_confirmed=0) starting/unknown
// exec on a live ready Pod via GET + atomic fence-absent within the 30s convergence window.
func (s *Service) reconcilePendingExecOnReady(ctx context.Context, rec Sandbox, sandboxDeadline time.Time) (handled bool, nudge bool) {
	pending, ok, err := s.store.GetPendingUnconfirmedExec(ctx, rec.ID)
	if err != nil {
		s.logger.Error("query pending sandbox exec failed", "sandbox_id", rec.ID, "err", err)
		return true, false
	}
	if !ok {
		return false, false
	}
	if expired, applied := s.expirePendingExecIfDue(ctx, rec, pending, sandboxDeadline, false); expired {
		return true, applied
	}

	if pending.Status == ExecStatusStarting {
		if s.isAttemptActive(pending.ExecID) {
			return true, false
		}
		promoted, err := s.store.MarkExecUnknownAndFence(ctx, rec.ID, pending.ExecID, s.now())
		if err != nil {
			s.logger.Error("promote orphaned starting exec to unknown failed", "sandbox_id", rec.ID, "exec_id", pending.ExecID, "err", err)
			return true, false
		}
		if !promoted {
			return true, false
		}
		// Re-read to obtain persisted converge_deadline_at.
		if refreshed, ok2, rErr := s.store.GetPendingUnconfirmedExec(ctx, rec.ID); rErr == nil && ok2 && refreshed.ExecID == pending.ExecID {
			pending = refreshed
		} else {
			pending.Status = ExecStatusUnknown
		}
	}

	convergeAt := s.execConvergeDeadline(pending, sandboxDeadline)
	rem := convergeAt.Sub(s.now())
	if rem <= 0 {
		_, applied := s.expirePendingExecIfDue(ctx, rec, pending, sandboxDeadline, false)
		return true, applied
	}
	probeCtx, cancel := context.WithTimeout(ctx, rem)
	defer cancel()

	resolved, shouldNudge, _ := s.probeAndResolveExec(probeCtx, rec, pending, convergeAt, true)
	if resolved {
		return true, shouldNudge
	}
	if expired, applied := s.expirePendingExecIfDue(ctx, rec, pending, sandboxDeadline, false); expired {
		return true, applied
	}
	return true, false
}

func matchesExecIdentity(state daemonv1.ExecState, rec ExecRecord) bool {
	return state.ExecID == rec.ExecID &&
		state.OpKey == rec.OpKey &&
		state.RequestFingerprint == rec.RequestFingerprint
}

// syncConfirmedActiveExecsOnReady syncs ALL confirmed non-terminal execs (up to 256)
// using a single batch metadata snapshot RPC (GET /v1/execs) and a single short SQLite
// transaction. Returns false on DB error so idle/termination transitions wait for retry.
func (s *Service) syncConfirmedActiveExecsOnReady(ctx context.Context, rec Sandbox, activeOp *daemonv1.ActiveOp) bool {
	if rec.PodUID == "" {
		return true
	}
	execs, err := s.store.ListNonTerminalSandboxExecs(ctx, rec.ID, daemonv1.ExecMaxPerSandbox)
	if err != nil {
		s.logger.Error("list non-terminal sandbox execs on ready failed", "sandbox_id", rec.ID, "err", err)
		return false
	}
	if len(execs) == 0 {
		return true
	}
	needSync := make(map[string]ExecRecord, len(execs))
	for _, e := range execs {
		if !e.DispatchConfirmed {
			continue
		}
		if activeOp != nil && activeOp.Kind == daemonv1.ActiveOpKindExec && activeOp.ID == e.ExecID && e.Status == ExecStatusRunning {
			continue
		}
		needSync[e.ExecID] = e
	}
	if len(needSync) == 0 {
		return true
	}

	items, listErr := s.runtime.ListExecs(ctx, rec.ID, rec.PodUID, false)
	if listErr != nil {
		// Transient daemon unreachable is NOT lost; wait for next ready pass.
		return true
	}
	matched := filterMatchedExecStates(items, needSync)
	if len(matched) == 0 {
		return true
	}
	if _, err := s.store.ApplyObservedExecStatesBatch(ctx, rec.ID, matched, false, s.now()); err != nil {
		s.logger.Error("batch persist observed exec states on ready failed", "sandbox_id", rec.ID, "err", err)
		return false
	}
	return true
}

// probeExecsBeforeDelete fetches ALL non-terminal exec results in ONE batch snapshot
// (GET /v1/execs, ONE K8s Pod check + ONE RPC) BEFORE StopDaemon / DeletePod and
// persists them in ONE short SQLite tx. Returns false on transient DB read/write errors
// so cleanup retries instead of deleting the Pod and losing already-observed facts;
// unreachable/gone daemon does NOT block deletion indefinitely.
func (s *Service) probeExecsBeforeDelete(ctx context.Context, rec Sandbox) bool {
	if rec.PodCleaned || rec.PodUID == "" {
		return true
	}
	execs, err := s.store.ListNonTerminalSandboxExecs(ctx, rec.ID, daemonv1.ExecMaxPerSandbox)
	if err != nil {
		s.logger.Error("list non-terminal sandbox execs before delete failed", "sandbox_id", rec.ID, "err", err)
		return false
	}
	if len(execs) == 0 {
		return true
	}

	probeCtx, cancel := context.WithTimeout(ctx, terminatingExecProbeBudget)
	defer cancel()

	expected := make(map[string]ExecRecord, len(execs))
	var unconfirmed []ExecRecord
	for _, e := range execs {
		expected[e.ExecID] = e
		if !e.DispatchConfirmed {
			unconfirmed = append(unconfirmed, e)
		}
	}

	items, listErr := s.runtime.ListExecs(probeCtx, rec.ID, rec.PodUID, true)
	if listErr != nil {
		// Daemon unreachable, timed out, or Pod already gone: never block DELETE indefinitely.
		return true
	}

	matched := filterMatchedExecStates(items, expected)
	seenInSnapshot := make(map[string]struct{}, len(matched))
	for _, st := range matched {
		seenInSnapshot[st.ExecID] = struct{}{}
	}
	if len(matched) > 0 {
		if _, err := s.store.ApplyObservedExecStatesBatch(ctx, rec.ID, matched, false, s.now()); err != nil {
			s.logger.Error("batch persist exec snapshot before delete failed; delaying Pod deletion", "sandbox_id", rec.ID, "err", err)
			return false
		}
	}

	// Any unconfirmed exec absent from the snapshot still uses strict atomic fence-absent.
	for _, e := range unconfirmed {
		if _, found := seenInSnapshot[e.ExecID]; found {
			continue
		}
		if e.Status == ExecStatusStarting && s.isAttemptActive(e.ExecID) {
			continue
		}
		if probeCtx.Err() != nil {
			return true
		}
		if _, _, dbErr := s.probeAndResolveExec(probeCtx, rec, e, time.Time{}, false); dbErr != nil {
			return false
		}
	}
	return true
}

func filterMatchedExecStates(items []daemonv1.ExecState, expected map[string]ExecRecord) []daemonv1.ExecState {
	matched := make([]daemonv1.ExecState, 0, len(expected))
	for _, st := range items {
		rec, ok := expected[st.ExecID]
		if !ok {
			continue
		}
		if !matchesExecIdentity(st, rec) {
			continue
		}
		matched = append(matched, st)
	}
	return matched
}

func (s *Service) probeAndResolveExec(ctx context.Context, rec Sandbox, pending ExecRecord, convergeAt time.Time, clearFence bool) (resolved bool, nudge bool, dbErr error) {
	if rec.PodUID == "" {
		return false, false, nil
	}
	state, err := s.runtime.GetExec(ctx, rec.ID, rec.PodUID, pending.ExecID, 0, true)
	if err == nil {
		if !matchesExecIdentity(state, pending) {
			return false, false, nil
		}
		if clearFence && !convergeAt.IsZero() && !s.now().Before(convergeAt) {
			return false, false, nil
		}
		_, applied, applyErr := s.store.ApplyObservedExecState(ctx, rec.ID, pending.ExecID, state, clearFence, s.now())
		if applyErr != nil {
			s.logger.Error("reconcile observed exec state failed", "sandbox_id", rec.ID, "exec_id", pending.ExecID, "err", applyErr)
			return false, false, applyErr
		}
		return applied, applied, nil
	}

	var apiErr *DaemonAPIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound && apiErr.Body.Code == daemonv1.ErrCodeExecNotFound {
		// ONLY exact internal EXEC_NOT_FOUND triggers fence-absent; generic 404 NOT_FOUND
		// from an older non-A5 daemon MUST NEVER be treated as absent!
		fenceResp, fErr := s.runtime.FenceExecAbsent(ctx, rec.ID, rec.PodUID, pending.ExecID, true)
		if fErr != nil {
			return false, false, nil
		}
		if !fenceResp.Existed {
			if !fenceResp.Fenced || fenceResp.Exec != nil {
				return false, false, nil
			}
			if clearFence && !convergeAt.IsZero() && !s.now().Before(convergeAt) {
				return false, false, nil
			}
			_, applied, mErr := s.store.MarkExecNotStarted(ctx, rec.ID, pending.ExecID, "", clearFence, s.now())
			if mErr != nil {
				s.logger.Error("persist exec absent fence not_started failed", "sandbox_id", rec.ID, "exec_id", pending.ExecID, "err", mErr)
				return false, false, mErr
			}
			return applied, applied, nil
		}
		if fenceResp.Fenced || fenceResp.Exec == nil {
			return false, false, nil
		}
		ex := *fenceResp.Exec
		if !matchesExecIdentity(ex, pending) {
			return false, false, nil
		}
		if clearFence && !convergeAt.IsZero() && !s.now().Before(convergeAt) {
			return false, false, nil
		}
		_, applied, applyErr := s.store.ApplyObservedExecState(ctx, rec.ID, pending.ExecID, ex, clearFence, s.now())
		if applyErr != nil {
			s.logger.Error("persist exec existed on fence-absent failed", "sandbox_id", rec.ID, "exec_id", pending.ExecID, "err", applyErr)
			return false, false, applyErr
		}
		return applied, applied, nil
	}
	return false, false, nil
}
