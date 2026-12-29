package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

const (
	UploadStatusStarting  = "starting"
	UploadStatusCommitted = "committed"
	UploadStatusFailed    = "failed"
	UploadStatusUnknown   = "unknown"

	UploadErrorNotReceived = "UPLOAD_NOT_RECEIVED"

	BusyRetryAfterSeconds = 1

	DefaultUploadConvergeGrace = 30 * time.Second
	DefaultUploadDirTimeout    = time.Duration(daemonv1.UploadDirTimeoutSeconds) * time.Second
	DefaultUploadFileTimeout   = time.Duration(daemonv1.UploadFileTimeoutSeconds) * time.Second
	DefaultExportTimeout       = time.Duration(daemonv1.ExportTimeoutSeconds) * time.Second
	DefaultStreamIdleTimeout   = time.Duration(daemonv1.UploadIdleTimeoutSeconds) * time.Second

	detachedPersistTimeout = 3 * time.Second
	terminatingProbeBudget = 2 * time.Second
)

var (
	ErrUnsupportedMediaType    = errors.New("unsupported media type")
	ErrPathNotFound            = errors.New("sandbox path not found")
	ErrUploadDeadlineExceeded  = errors.New("sandbox upload deadline exceeded")
	ErrBusy                    = errors.New("sandbox is busy")
	ErrUploadInProgress        = errors.New("sandbox upload is already in progress")
	ErrUploadKeyFailed         = errors.New("sandbox upload key already failed")
	ErrUploadTargetExists      = errors.New("sandbox upload target already exists")
	ErrInvalidState            = errors.New("sandbox is not ready for this operation")
	ErrWriteFenced             = errors.New("sandbox write operations are fenced")
	ErrContentUnavailable      = errors.New("sandbox content is unavailable")
	ErrPayloadTooLarge         = errors.New("sandbox payload too large")
	ErrDigestMismatch          = errors.New("sandbox upload content digest mismatch")
	ErrArchiveInvalid          = errors.New("sandbox archive or file structure invalid")
	ErrOperationUnknown        = errors.New("sandbox operation outcome is unknown")
	ErrOperationUnknownTimeout = errors.New("sandbox operation timed out with unknown outcome")
)

// UploadRecord is the persistent metadata row stored in SQLite (zero file bytes).
type UploadRecord struct {
	SandboxID          string
	CallerID           string
	UploadKey          string
	AttemptID          string
	RequestFingerprint string
	Mode               string
	Target             string
	ContentSHA256      string
	Status             string
	Source             string
	CompressedBytes    int64
	UncompressedBytes  int64
	EntryCount         int
	UploadDeadlineAt   string
	CommittedAt        string
	ErrorCode          string
	CreatedAt          string
	UpdatedAt          string
}

// UploadReceipt is the public HTTP JSON representation returned by POST /uploads
// and GET /upload-keys/{uploadKey}.
type UploadReceipt struct {
	SandboxID          string  `json:"sandboxId"`
	UploadKey          string  `json:"uploadKey"`
	RequestFingerprint string  `json:"requestFingerprint"`
	Mode               string  `json:"mode"`
	Target             string  `json:"target"`
	ContentSHA256      string  `json:"contentSha256"`
	Status             string  `json:"status"`
	Source             *string `json:"source"`
	CompressedBytes    int64   `json:"compressedBytes"`
	UncompressedBytes  int64   `json:"uncompressedBytes"`
	EntryCount         int     `json:"entryCount"`
	CommittedAt        *string `json:"committedAt"`
	ErrorCode          *string `json:"errorCode"`
	ContentAvailable   bool    `json:"contentAvailable"`
}

// ToReceipt projects an immutable UploadRecord alongside real-time contentAvailable.
func (u UploadRecord) ToReceipt(contentAvailable bool) UploadReceipt {
	return UploadReceipt{
		SandboxID:          u.SandboxID,
		UploadKey:          u.UploadKey,
		RequestFingerprint: u.RequestFingerprint,
		Mode:               u.Mode,
		Target:             u.Target,
		ContentSHA256:      u.ContentSHA256,
		Status:             u.Status,
		Source:             strPtrOrNil(u.Source),
		CompressedBytes:    u.CompressedBytes,
		UncompressedBytes:  u.UncompressedBytes,
		EntryCount:         u.EntryCount,
		CommittedAt:        strPtrOrNil(u.CommittedAt),
		ErrorCode:          strPtrOrNil(u.ErrorCode),
		ContentAvailable:   contentAvailable,
	}
}

// BeginUploadParams carries validated inputs for atomic SQLite upload admission.
type BeginUploadParams struct {
	CallerID           string
	SandboxID          string
	UploadKey          string
	AttemptID          string
	RequestFingerprint string
	Mode               string
	Target             string
	ContentSHA256      string
	ContentLength      int64
	MaxPayloadBytes    int64
	UploadTimeout      time.Duration
	Now                time.Time
}

// BeginUploadResult reports either an existing committed replay or a newly reserved starting row.
type BeginUploadResult struct {
	Sandbox         Sandbox
	Upload          UploadRecord
	ReplayCommitted bool
}

// UploadParams holds validated HTTP inputs for Service.Upload.
type UploadParams struct {
	CallerID      string
	SandboxID     string
	UploadKey     string
	Mode          string
	Target        string
	ContentSHA256 string
	ContentType   string
	ContentLength int64
	IdleTimeout   time.Duration
	Body          io.Reader
}

// ExportParams holds validated HTTP inputs for Service.Export.
type ExportParams struct {
	CallerID    string
	SandboxID   string
	IdleTimeout time.Duration
	Request     []byte
}

// ExportResult holds the verified daemon export stream and endpoint budgets.
type ExportResult struct {
	Stream      *ExportStream
	MaxDuration time.Duration
	IdleTimeout time.Duration
}

type canonicalUploadPayload struct {
	ContentSHA256 string `json:"contentSha256"`
	Mode          string `json:"mode"`
	Target        string `json:"target"`
}

// ComputeUploadFingerprint computes "sha256:" + lowerHex(SHA256(canonicalUTF8JSON({contentSha256,mode,target}))).
func ComputeUploadFingerprint(contentSHA256, mode, target string) (string, error) {
	payload := canonicalUploadPayload{
		ContentSHA256: contentSHA256,
		Mode:          mode,
		Target:        target,
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return "", fmt.Errorf("encode canonical upload payload: %w", err)
	}
	canonical := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	sum := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// VerifySandboxOwnership checks whether sandboxID exists and belongs to callerID
// (pure SQLite read, zero side effects) so callers receive identical 404 SANDBOX_NOT_FOUND
// before any parameter or content validation.
func (s *Service) VerifySandboxOwnership(ctx context.Context, callerID, sandboxID string) error {
	_, err := s.store.GetSandbox(ctx, callerID, sandboxID)
	return err
}

// RecoverOnStartup atomically promotes any leftover starting uploads and unconfirmed
// starting execs from a prior CP process into unknown and sets sandboxes.write_fenced=true
// before HTTP routes open. Already-confirmed running execs are NOT treated as uninitiated.
// Callers MUST refuse startup if this returns an error.
func (s *Service) RecoverOnStartup(ctx context.Context) (int64, error) {
	nUploads, err := s.store.RecoverPendingUploadsOnStartup(ctx, s.now())
	if err != nil {
		return 0, fmt.Errorf("recover pending sandbox uploads on startup: %w", err)
	}
	nExecs, err := s.store.RecoverPendingExecsOnStartup(ctx, s.now())
	if err != nil {
		return 0, fmt.Errorf("recover pending sandbox execs on startup: %w", err)
	}
	total := nUploads + nExecs
	if total > 0 {
		s.nudge()
	}
	return total, nil
}

// GetUploadByKey performs a pure SQLite read-only lookup of an upload key.
// Never contacts daemon, never triggers reconciliation, never renews idleTimeout.
func (s *Service) GetUploadByKey(ctx context.Context, callerID, sandboxID, uploadKey string) (UploadReceipt, error) {
	rec, sb, err := s.store.GetSandboxUpload(ctx, callerID, sandboxID, uploadKey)
	if err != nil {
		return UploadReceipt{}, err
	}
	return rec.ToReceipt(sb.State == StateReady), nil
}

// Upload performs atomic placeholder admission in SQLite and streams the raw body
// directly to the K8s-verified daemon without buffering on CP disk.
func (s *Service) Upload(ctx context.Context, params UploadParams) (UploadReceipt, bool, error) {
	if !IsValidKey(params.UploadKey) {
		return UploadReceipt{}, false, invalidArg("invalid Idempotency-Key")
	}
	if !daemonv1.IsValidUploadMode(params.Mode) {
		return UploadReceipt{}, false, invalidArg("invalid X-AP-Upload-Mode")
	}
	normTarget, err := daemonv1.NormalizeUploadTarget(params.Mode, params.Target)
	if err != nil {
		return UploadReceipt{}, false, invalidArg("invalid X-AP-Upload-Target")
	}
	if !daemonv1.IsValidSHA256Hex(params.ContentSHA256) {
		return UploadReceipt{}, false, invalidArg("invalid X-AP-Content-SHA256")
	}
	if params.ContentType != daemonv1.ExpectedUploadContentType(params.Mode) {
		return UploadReceipt{}, false, ErrUnsupportedMediaType
	}
	fp, err := ComputeUploadFingerprint(params.ContentSHA256, params.Mode, normTarget)
	if err != nil {
		return UploadReceipt{}, false, err
	}

	uploadTimeout := DefaultUploadDirTimeout
	maxPayload := UploadDirCompressedMaxBytes
	if params.Mode == daemonv1.UploadModeFile {
		uploadTimeout = DefaultUploadFileTimeout
		maxPayload = UploadFileMaxBytes
	}
	idleTimeout := params.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = DefaultStreamIdleTimeout
	}

	// Register a unique per-attempt ID BEFORE BeginSandboxUpload so there is ZERO
	// race window between SQLite inserting status='starting' and in-flight ownership
	// registration, and so a BUSY rollback + same-key retry never deletes the newer
	// attempt's ownership entry.
	attemptID, err := newCreationID()
	if err != nil {
		return UploadReceipt{}, false, err
	}
	s.markAttemptActive(attemptID)
	needsReconcile := false
	defer func() {
		s.unmarkAttemptActive(attemptID)
		if needsReconcile {
			s.nudge()
		}
	}()

	begin, err := s.store.BeginSandboxUpload(ctx, BeginUploadParams{
		CallerID:           params.CallerID,
		SandboxID:          params.SandboxID,
		UploadKey:          params.UploadKey,
		AttemptID:          attemptID,
		RequestFingerprint: fp,
		Mode:               params.Mode,
		Target:             normTarget,
		ContentSHA256:      params.ContentSHA256,
		ContentLength:      params.ContentLength,
		MaxPayloadBytes:    maxPayload,
		UploadTimeout:      uploadTimeout,
		Now:                s.now(),
	})
	if err != nil {
		return UploadReceipt{}, false, err
	}
	if begin.ReplayCommitted {
		return begin.Upload.ToReceipt(begin.Sandbox.State == StateReady), false, nil
	}

	uploadDeadlineAt, err := parseTimestamp(begin.Upload.UploadDeadlineAt)
	if err != nil {
		needsReconcile = true
		s.fenceUploadDetached(params.SandboxID, params.UploadKey, attemptID)
		return UploadReceipt{}, false, ErrOperationUnknown
	}
	remaining := uploadDeadlineAt.Sub(s.now())
	if remaining <= 0 {
		rolledBack, rbErr := s.rollbackDetached(params.SandboxID, params.UploadKey, attemptID)
		if rbErr != nil || !rolledBack {
			needsReconcile = true
			s.fenceUploadDetached(params.SandboxID, params.UploadKey, attemptID)
			return UploadReceipt{}, false, ErrOperationUnknown
		}
		return UploadReceipt{}, false, ErrInvalidState
	}

	// Propagate caller ctx to StreamUpload so inbound/downstream disconnect cancels
	// the upstream daemon connection promptly rather than detaching on Background.
	receiptWire, statusCode, streamErr := s.runtime.StreamUpload(ctx, UploadStreamRequest{
		SandboxID:        begin.Sandbox.ID,
		ExpectedPodUID:   begin.Sandbox.PodUID,
		UploadKey:        params.UploadKey,
		Mode:             params.Mode,
		Target:           normTarget,
		ContentSHA256:    params.ContentSHA256,
		ContentType:      params.ContentType,
		UploadDeadlineAt: uploadDeadlineAt,
		MaxDuration:      remaining,
		IdleTimeout:      idleTimeout,
		Body:             params.Body,
	})
	if streamErr != nil {
		return s.handleUploadDispatchError(params.CallerID, params.SandboxID, params.UploadKey, attemptID, streamErr, &needsReconcile)
	}

	if !isValidCommittedUploadReceipt(receiptWire, params.UploadKey, params.Mode, normTarget, params.ContentSHA256) {
		needsReconcile = true
		s.fenceUploadDetached(params.SandboxID, params.UploadKey, attemptID)
		return UploadReceipt{}, false, ErrOperationUnknown
	}

	// Persist committed receipt with a short detached SQLite context so a client
	// disconnect right after daemon returns 201 does not drop local persistence.
	persistCtx, cancelPersist := context.WithTimeout(context.Background(), detachedPersistTimeout)
	defer cancelPersist()
	applied, err := s.store.CompleteUploadCommitted(persistCtx, params.SandboxID, params.UploadKey, attemptID, receiptWire, false, s.now())
	if err != nil {
		s.logger.Error("persist committed sandbox upload failed; fencing for background reconciliation", "sandbox_id", params.SandboxID, "upload_key", params.UploadKey)
		needsReconcile = true
		s.fenceUploadDetached(params.SandboxID, params.UploadKey, attemptID)
		return UploadReceipt{}, false, ErrOperationUnknown
	}
	if !applied {
		// If a concurrent terminating probe already persisted this exact attempt as
		// committed, return the persisted receipt instead of falsely returning 503.
		if rec, sb, ok := s.inspectFinalizedAttempt(params.CallerID, params.SandboxID, params.UploadKey, attemptID); ok {
			if rec.Status == UploadStatusCommitted {
				return rec.ToReceipt(sb.State == StateReady), statusCode == http.StatusCreated, nil
			}
			if sb.State == StateTerminated || sb.State == StateCancelled {
				return UploadReceipt{}, false, ErrOperationUnknown
			}
		}
		// Row was already finalized differently or superseded; never fake 201 success.
		needsReconcile = true
		return UploadReceipt{}, false, ErrOperationUnknown
	}

	contentAvail := true
	if sb, getErr := s.store.GetSandboxInternal(persistCtx, params.SandboxID); getErr == nil {
		contentAvail = sb.State == StateReady
	}
	storedRec := begin.Upload
	storedRec.Status = UploadStatusCommitted
	storedRec.Source = receiptWire.Source
	storedRec.CompressedBytes = receiptWire.CompressedBytes
	storedRec.UncompressedBytes = receiptWire.UncompressedBytes
	storedRec.EntryCount = receiptWire.EntryCount
	if receiptWire.CommittedAt != nil {
		storedRec.CommittedAt = *receiptWire.CommittedAt
	}
	storedRec.ErrorCode = ""

	created := statusCode == http.StatusCreated
	return storedRec.ToReceipt(contentAvail), created, nil
}

func (s *Service) handleUploadDispatchError(callerID, sandboxID, uploadKey, attemptID string, err error, needsReconcile *bool) (UploadReceipt, bool, error) {
	var apiErr *DaemonAPIError
	var result, persistErr error
	var applied bool
	switch {
	case errors.Is(err, ErrRuntimePreDialFailed):
		result = ErrUnavailable
		if errors.Is(err, ErrRuntimePodNotFound) || errors.Is(err, ErrRuntimePodNotRunning) ||
			errors.Is(err, ErrRuntimePodUIDMismatch) || errors.Is(err, ErrRuntimeOwnershipMismatch) {
			result = ErrInvalidState
		}
		applied, persistErr = s.rollbackDetached(sandboxID, uploadKey, attemptID)
	case errors.As(err, &apiErr):
		switch apiErr.Body.Code {
		case daemonv1.ErrCodeBusy:
			result = ErrBusy
			applied, persistErr = s.rollbackDetached(sandboxID, uploadKey, attemptID)
		case daemonv1.ErrCodeUploadFenced:
			result = ErrUploadKeyFailed
			applied, persistErr = s.completeFailedDetached(sandboxID, uploadKey, attemptID, "", UploadErrorNotReceived, false)
		default:
			if code, mapped, known := mapDaemonUploadFailure(apiErr.Body.Code); known {
				result = mapped
				applied, persistErr = s.completeFailedDetached(sandboxID, uploadKey, attemptID, daemonv1.SourceSandbox, code, false)
			}
		}
	}
	// A terminating probe can close the same attempt before the HTTP response arrives.
	if result != nil && persistErr == nil && (applied || s.isAttemptFinalizedOrTerminal(callerID, sandboxID, uploadKey, attemptID)) {
		return UploadReceipt{}, false, result
	}

	// Unconfirmed disconnect, timeout, TLS/identity invalid, older daemon 404, or
	// unrecognized error code: NEVER guess failed, NEVER rollback, NEVER replay.
	*needsReconcile = true
	s.fenceUploadDetached(sandboxID, uploadKey, attemptID)
	if errors.Is(err, ErrRuntimeDaemonTimeout) {
		return UploadReceipt{}, false, ErrOperationUnknownTimeout
	}
	return UploadReceipt{}, false, ErrOperationUnknown
}

func (s *Service) inspectFinalizedAttempt(callerID, sandboxID, uploadKey, attemptID string) (UploadRecord, Sandbox, bool) {
	pCtx, cancel := context.WithTimeout(context.Background(), detachedPersistTimeout)
	defer cancel()
	rec, sb, err := s.store.GetSandboxUpload(pCtx, callerID, sandboxID, uploadKey)
	if err != nil || rec.AttemptID != attemptID {
		return UploadRecord{}, Sandbox{}, false
	}
	return rec, sb, true
}

func (s *Service) isAttemptFinalizedOrTerminal(callerID, sandboxID, uploadKey, attemptID string) bool {
	rec, sb, ok := s.inspectFinalizedAttempt(callerID, sandboxID, uploadKey, attemptID)
	if !ok {
		return false
	}
	if rec.Status == UploadStatusFailed {
		return true
	}
	return rec.Status == UploadStatusUnknown && (sb.State == StateTerminated || sb.State == StateCancelled)
}

func mapDaemonUploadFailure(daemonCode string) (publicCode string, domainErr error, deterministic bool) {
	switch daemonCode {
	case daemonv1.ErrCodeUploadDeadlineExceeded:
		return "SANDBOX_UPLOAD_DEADLINE_EXCEEDED", ErrUploadDeadlineExceeded, true
	case daemonv1.ErrCodeUploadTargetExists:
		return "SANDBOX_UPLOAD_TARGET_EXISTS", ErrUploadTargetExists, true
	case daemonv1.ErrCodePayloadTooLarge:
		return "SANDBOX_PAYLOAD_TOO_LARGE", ErrPayloadTooLarge, true
	case daemonv1.ErrCodeDigestMismatch:
		return "SANDBOX_DIGEST_MISMATCH", ErrDigestMismatch, true
	case daemonv1.ErrCodeArchiveInvalid, daemonv1.ErrCodeSymlinkEscapesRoot, daemonv1.ErrCodeUnsupportedFileType:
		return "SANDBOX_ARCHIVE_INVALID", ErrArchiveInvalid, true
	case daemonv1.ErrCodePathNotFound:
		return "SANDBOX_PATH_NOT_FOUND", ErrPathNotFound, true
	case daemonv1.ErrCodeStopping, daemonv1.ErrCodeDeadlineExpired, daemonv1.ErrCodeIdleFenced, daemonv1.ErrCodeDaemonUnhealthy:
		return "SANDBOX_INVALID_STATE", ErrInvalidState, true
	default:
		return "", nil, false
	}
}

// mapRecognizedDaemonFailureForReceipt maps ONLY recognized daemon failure codes to
// public error codes. Unknown/unrecognized codes return ok=false and MUST NOT be
// defaulted to SANDBOX_ARCHIVE_INVALID.
func mapRecognizedDaemonFailureForReceipt(daemonCode string) (string, bool) {
	pub, _, ok := mapDaemonUploadFailure(daemonCode)
	return pub, ok
}

func isValidCommittedUploadReceipt(state daemonv1.UploadState, wantKey, wantMode, wantTarget, wantSHA string) bool {
	if state.UploadKey != wantKey ||
		state.Mode != wantMode ||
		state.Target != wantTarget ||
		state.ContentSHA256 != wantSHA ||
		state.Status != daemonv1.UploadStatusCommitted ||
		state.Source != daemonv1.SourceSandbox ||
		state.CommittedAt == nil ||
		(state.ErrorCode != nil && *state.ErrorCode != "") ||
		state.CompressedBytes < 0 ||
		state.UncompressedBytes < 0 ||
		state.EntryCount < 0 {
		return false
	}
	if _, err := parseTimestamp(*state.CommittedAt); err != nil {
		return false
	}
	if wantMode == daemonv1.UploadModeFile {
		return state.EntryCount == 1 && state.CompressedBytes == state.UncompressedBytes
	}
	return state.CompressedBytes > 0
}

func (s *Service) rollbackDetached(sandboxID, uploadKey, attemptID string) (bool, error) {
	pCtx, cancel := context.WithTimeout(context.Background(), detachedPersistTimeout)
	defer cancel()
	applied, err := s.store.RollbackStartingUpload(pCtx, sandboxID, uploadKey, attemptID)
	if err != nil {
		s.logger.Error("rollback starting sandbox upload failed", "sandbox_id", sandboxID, "upload_key", uploadKey, "err", err)
	}
	return applied, err
}

func (s *Service) completeFailedDetached(sandboxID, uploadKey, attemptID, source, errorCode string, clearFence bool) (bool, error) {
	pCtx, cancel := context.WithTimeout(context.Background(), detachedPersistTimeout)
	defer cancel()
	applied, err := s.store.CompleteUploadFailed(pCtx, sandboxID, uploadKey, attemptID, source, errorCode, clearFence, s.now())
	if err != nil {
		s.logger.Error("persist failed sandbox upload failed", "sandbox_id", sandboxID, "upload_key", uploadKey, "err", err)
	}
	return applied, err
}

func (s *Service) fenceUploadDetached(sandboxID, uploadKey, attemptID string) {
	pCtx, cancel := context.WithTimeout(context.Background(), detachedPersistTimeout)
	defer cancel()
	if _, err := s.store.MarkUploadUnknownAndFence(pCtx, sandboxID, uploadKey, attemptID, s.now()); err != nil {
		s.logger.Error("mark sandbox upload unknown and fence failed", "sandbox_id", sandboxID, "upload_key", uploadKey, "err", err)
	}
}

// Export checks ownership, state/writeFenced/upload gates, and opens a verified
// streaming multipart/mixed export directly from the K8s-verified daemon.
func (s *Service) Export(ctx context.Context, params ExportParams) (ExportResult, error) {
	sb, err := s.store.GetSandbox(ctx, params.CallerID, params.SandboxID)
	if err != nil {
		return ExportResult{}, err
	}
	// Forward the exact validated bytes. Re-encoding paths or adding the
	// default format can exceed the same 16 KiB limit on existing daemons.
	if _, err := daemonv1.ParseStrictExportRequest(params.Request); err != nil {
		return ExportResult{}, &ValidationError{Message: err.Error()}
	}
	maxDur, err := s.exportBudget(ctx, sb)
	if err != nil {
		return ExportResult{}, err
	}
	idleTimeout := params.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = DefaultStreamIdleTimeout
	}

	stream, err := s.runtime.StreamExport(ctx, sb.ID, sb.PodUID, params.Request, maxDur, idleTimeout)
	if err != nil {
		return ExportResult{}, mapExportRuntimeError(err)
	}
	return ExportResult{
		Stream:      stream,
		MaxDuration: maxDur,
		IdleTimeout: idleTimeout,
	}, nil
}

func (s *Service) exportBudget(ctx context.Context, sb Sandbox) (time.Duration, error) {
	if IsTerminalState(sb.State) {
		return 0, ErrContentUnavailable
	}
	if sb.State != StateReady {
		return 0, ErrInvalidState
	}
	if sb.WriteFenced {
		return 0, ErrWriteFenced
	}
	if pending, ok, err := s.store.GetPendingSandboxUpload(ctx, sb.ID); err != nil {
		return 0, err
	} else if ok {
		if pending.Status == UploadStatusUnknown {
			return 0, ErrWriteFenced
		}
		return 0, ErrBusy
	}
	if pendingExec, ok, err := s.store.GetPendingUnconfirmedExec(ctx, sb.ID); err != nil {
		return 0, err
	} else if ok {
		if pendingExec.Status == ExecStatusUnknown {
			return 0, ErrWriteFenced
		}
		return 0, ErrBusy
	}
	deadlineAt, err := parseTimestamp(sb.DeadlineAt)
	rem := deadlineAt.Sub(s.now())
	if err != nil || rem <= 0 {
		return 0, ErrInvalidState
	}
	return min(rem, DefaultExportTimeout), nil
}

type FileStream struct {
	Size   int64
	SHA256 string
	Body   io.ReadCloser
}

// DownloadFile checks ownership before parsing the query, just as Export does for its JSON.
func (s *Service) DownloadFile(ctx context.Context, callerID, sandboxID, rawQuery string, idle time.Duration) (*FileStream, time.Duration, error) {
	sb, err := s.store.GetSandbox(ctx, callerID, sandboxID)
	if err != nil {
		return nil, 0, err
	}
	path, err := daemonv1.ParseFileQuery(rawQuery)
	if err != nil {
		return nil, 0, invalidArg(err.Error())
	}
	budget, err := s.exportBudget(ctx, sb)
	if err != nil {
		return nil, 0, err
	}
	stream, err := s.runtime.StreamFile(ctx, sb.ID, sb.PodUID, path, budget, idle)
	if err != nil {
		return nil, 0, mapExportRuntimeError(err)
	}
	return stream, budget, nil
}

func mapExportRuntimeError(err error) error {
	if errors.Is(err, ErrRuntimePodNotFound) || errors.Is(err, ErrRuntimePodNotRunning) {
		return ErrContentUnavailable
	}
	var apiErr *DaemonAPIError
	if errors.As(err, &apiErr) {
		switch apiErr.Body.Code {
		case daemonv1.ErrCodeInvalidArgument:
			return invalidArg("invalid export request")
		case daemonv1.ErrCodePathNotFound:
			return ErrPathNotFound
		case daemonv1.ErrCodeSymlinkEscapesRoot, daemonv1.ErrCodeUnsupportedFileType, daemonv1.ErrCodeArchiveInvalid:
			return ErrArchiveInvalid
		case daemonv1.ErrCodePayloadTooLarge:
			return ErrPayloadTooLarge
		case daemonv1.ErrCodeBusy:
			return ErrBusy
		case daemonv1.ErrCodeIdleFenced, daemonv1.ErrCodeStopping, daemonv1.ErrCodeDeadlineExpired, daemonv1.ErrCodeDaemonUnhealthy:
			return ErrInvalidState
		}
	}
	if errors.Is(err, ErrRuntimeDaemonTimeout) {
		return ErrOperationUnknownTimeout
	}
	return ErrUnavailable
}

// ---- Background & termination upload reconciliation ----

func (s *Service) markAttemptActive(attemptID string) {
	s.mu.Lock()
	s.activeAttempts[attemptID] = struct{}{}
	s.mu.Unlock()
}

func (s *Service) unmarkAttemptActive(attemptID string) {
	s.mu.Lock()
	delete(s.activeAttempts, attemptID)
	s.mu.Unlock()
}

func (s *Service) isAttemptActive(attemptID string) bool {
	s.mu.Lock()
	_, ok := s.activeAttempts[attemptID]
	s.mu.Unlock()
	return ok
}

func (s *Service) uploadConvergeDeadline(upload UploadRecord, sandboxDeadline time.Time) time.Time {
	uploadDeadline, err := parseTimestamp(upload.UploadDeadlineAt)
	if err != nil {
		return sandboxDeadline
	}
	converge := uploadDeadline.Add(DefaultUploadConvergeGrace)
	if !sandboxDeadline.IsZero() && sandboxDeadline.Before(converge) {
		return sandboxDeadline
	}
	return converge
}

// expirePendingUploadIfDue implements the single unified expiration decision for
// both normal ready reconciliation and transient K8s observation errors: once
// min(sandbox.deadlineAt, uploadDeadlineAt+30s) is reached while the exact
// (uploadKey, attemptID) is still pending, atomically fence and transition ready ->
// terminating in one CAS transaction without relying on stale snapshots.
func (s *Service) expirePendingUploadIfDue(ctx context.Context, rec Sandbox, pending UploadRecord, sandboxDeadline time.Time, k8sErr bool) (expired bool, applied bool) {
	convergeAt := s.uploadConvergeDeadline(pending, sandboxDeadline)
	now := s.now()
	if now.Before(convergeAt) {
		return false, false
	}
	reason := ReasonWriteFenceTimeout
	if !sandboxDeadline.IsZero() && !now.Before(sandboxDeadline) {
		if k8sErr {
			// Preserve NULL termination_reason so cleanup attributes earlier kubelet OOM/exit facts first.
			reason = ""
		} else {
			reason = ReasonDeadlineExceeded
		}
	}
	applied, err := s.store.ExpirePendingUploadAndTerminate(ctx, rec.ID, pending.UploadKey, pending.AttemptID, reason, now)
	if err != nil {
		s.logger.Error("expire pending sandbox upload and terminate failed", "sandbox_id", rec.ID, "upload_key", pending.UploadKey, "err", err)
		return true, false
	}
	return true, applied
}

// checkPendingUploadDeadlineOnK8sError enforces the convergence deadline even when
// transient K8s observation errors occur so an unconfirmed upload never bypasses
// min(sandbox.deadlineAt, uploadDeadlineAt + 30s).
func (s *Service) checkPendingUploadDeadlineOnK8sError(ctx context.Context, rec Sandbox, sandboxDeadline time.Time) bool {
	pending, ok, err := s.store.GetPendingSandboxUpload(ctx, rec.ID)
	if err != nil || !ok {
		return false
	}
	if expired, applied := s.expirePendingUploadIfDue(ctx, rec, pending, sandboxDeadline, true); expired {
		return applied
	}
	if pending.Status == UploadStatusStarting && !s.isAttemptActive(pending.AttemptID) {
		if _, err := s.store.MarkUploadUnknownAndFence(ctx, rec.ID, pending.UploadKey, pending.AttemptID, s.now()); err != nil {
			s.logger.Error("promote orphaned starting upload on k8s error failed", "sandbox_id", rec.ID, "upload_key", pending.UploadKey, "err", err)
		}
	}
	return false
}

// reconcilePendingUploadOnReady runs inside the single-writer ready reconciler
// whenever a pending (starting/unknown) upload exists on a live Pod.
func (s *Service) reconcilePendingUploadOnReady(ctx context.Context, rec Sandbox, sandboxDeadline time.Time) (handled bool, nudge bool) {
	pending, ok, err := s.store.GetPendingSandboxUpload(ctx, rec.ID)
	if err != nil {
		s.logger.Error("query pending sandbox upload failed", "sandbox_id", rec.ID, "err", err)
		return true, false
	}
	if !ok {
		return false, false
	}
	// Check expiration FIRST: once past min(sandbox.deadlineAt, uploadDeadlineAt+30s),
	// never probe to clearFence/reopen; atomically transition ready -> terminating
	// conditional on this exact attemptID.
	if expired, applied := s.expirePendingUploadIfDue(ctx, rec, pending, sandboxDeadline, false); expired {
		return true, applied
	}

	if pending.Status == UploadStatusStarting {
		if s.isAttemptActive(pending.AttemptID) {
			return true, false
		}
		// Orphaned starting row whose owning attemptID is no longer active in this process:
		// CAS-promote ONLY this exact attemptID. If CAS misses (row already committed,
		// rolled back, or superseded by a newer attempt), NEVER probe or fence-absent!
		promoted, err := s.store.MarkUploadUnknownAndFence(ctx, rec.ID, pending.UploadKey, pending.AttemptID, s.now())
		if err != nil {
			s.logger.Error("promote orphaned starting upload to unknown failed", "sandbox_id", rec.ID, "upload_key", pending.UploadKey, "err", err)
			return true, false
		}
		if !promoted {
			return true, false
		}
		pending.Status = UploadStatusUnknown
	}

	convergeAt := s.uploadConvergeDeadline(pending, sandboxDeadline)
	rem := convergeAt.Sub(s.now())
	if rem <= 0 {
		_, applied := s.expirePendingUploadIfDue(ctx, rec, pending, sandboxDeadline, false)
		return true, applied
	}
	probeCtx, cancel := context.WithTimeout(ctx, rem)
	defer cancel()

	resolved, shouldNudge := s.probeAndResolveUpload(probeCtx, rec, pending, convergeAt, true)
	if resolved {
		return true, shouldNudge
	}
	if expired, applied := s.expirePendingUploadIfDue(ctx, rec, pending, sandboxDeadline, false); expired {
		return true, applied
	}
	return true, false
}

// probeUploadBeforeDelete performs a single bounded check against the original Pod UID
// before graceful stop/deletion so confirmed committed/failed receipts are preserved
// without delaying hard deadlines, clearing write_fenced, or reopening the sandbox.
func (s *Service) probeUploadBeforeDelete(ctx context.Context, rec Sandbox) {
	if rec.PodCleaned || rec.PodUID == "" {
		return
	}
	pending, ok, err := s.store.GetPendingSandboxUpload(ctx, rec.ID)
	if err != nil || !ok {
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, terminatingProbeBudget)
	defer cancel()
	if pending.Status == UploadStatusStarting && s.isAttemptActive(pending.AttemptID) {
		if state, getErr := s.runtime.GetUpload(probeCtx, rec.ID, rec.PodUID, pending.UploadKey, true); getErr == nil {
			_, _ = s.applyObservedDaemonUpload(probeCtx, rec.ID, pending, state, time.Time{}, false)
		}
		return
	}
	_, _ = s.probeAndResolveUpload(probeCtx, rec, pending, time.Time{}, false)
}

func (s *Service) probeAndResolveUpload(ctx context.Context, rec Sandbox, pending UploadRecord, convergeAt time.Time, clearFence bool) (resolved bool, nudge bool) {
	if rec.PodUID == "" {
		return false, false
	}
	state, err := s.runtime.GetUpload(ctx, rec.ID, rec.PodUID, pending.UploadKey, true)
	if err == nil {
		return s.applyObservedDaemonUpload(ctx, rec.ID, pending, state, convergeAt, clearFence)
	}

	var apiErr *DaemonAPIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound && apiErr.Body.Code == daemonv1.ErrCodeUploadNotFound {
		// ONLY exact internal UPLOAD_NOT_FOUND triggers fence-absent; generic 404
		// from an older non-A4 daemon MUST NEVER be treated as absent!
		fenceResp, fErr := s.runtime.FenceUploadAbsent(ctx, rec.ID, rec.PodUID, pending.UploadKey, true)
		if fErr != nil {
			return false, false
		}
		if !fenceResp.Existed {
			if !fenceResp.Fenced || fenceResp.Upload != nil {
				return false, false
			}
			if clearFence && !convergeAt.IsZero() && !s.now().Before(convergeAt) {
				// Crossed convergence deadline during probe: let expirePendingUploadIfDue
				// transition ready -> terminating atomically; pre-delete probe can still
				// record factual evidence without unfencing or reopening.
				return false, false
			}
			applied, err := s.store.CompleteUploadFailed(ctx, rec.ID, pending.UploadKey, pending.AttemptID, "", UploadErrorNotReceived, clearFence, s.now())
			if err != nil {
				s.logger.Error("persist upload absent fence failure failed", "sandbox_id", rec.ID, "upload_key", pending.UploadKey, "err", err)
				return false, false
			}
			return applied, applied
		}
		if fenceResp.Fenced || fenceResp.Upload == nil {
			return false, false
		}
		return s.applyObservedDaemonUpload(ctx, rec.ID, pending, *fenceResp.Upload, convergeAt, clearFence)
	}
	return false, false
}

func (s *Service) applyObservedDaemonUpload(ctx context.Context, sandboxID string, pending UploadRecord, state daemonv1.UploadState, convergeAt time.Time, clearFence bool) (resolved bool, nudge bool) {
	if state.UploadKey != pending.UploadKey ||
		state.Mode != pending.Mode ||
		state.Target != pending.Target ||
		state.ContentSHA256 != pending.ContentSHA256 ||
		state.Source != daemonv1.SourceSandbox {
		return false, false
	}
	if clearFence && !convergeAt.IsZero() && !s.now().Before(convergeAt) {
		return false, false
	}
	switch state.Status {
	case daemonv1.UploadStatusCommitted:
		if !isValidCommittedUploadReceipt(state, pending.UploadKey, pending.Mode, pending.Target, pending.ContentSHA256) {
			return false, false
		}
		applied, err := s.store.CompleteUploadCommitted(ctx, sandboxID, pending.UploadKey, pending.AttemptID, state, clearFence, s.now())
		if err != nil {
			s.logger.Error("reconcile committed upload persist failed", "sandbox_id", sandboxID, "upload_key", pending.UploadKey, "err", err)
			return false, false
		}
		return applied, applied

	case daemonv1.UploadStatusFailed:
		if state.CommittedAt != nil && *state.CommittedAt != "" {
			return false, false
		}
		if state.ErrorCode == nil || *state.ErrorCode == "" {
			return false, false
		}
		pubCode, ok := mapRecognizedDaemonFailureForReceipt(*state.ErrorCode)
		if !ok {
			return false, false
		}
		applied, err := s.store.CompleteUploadFailed(ctx, sandboxID, pending.UploadKey, pending.AttemptID, daemonv1.SourceSandbox, pubCode, clearFence, s.now())
		if err != nil {
			s.logger.Error("reconcile failed upload persist failed", "sandbox_id", sandboxID, "upload_key", pending.UploadKey, "err", err)
			return false, false
		}
		return applied, applied

	case daemonv1.UploadStatusReceiving:
		return false, false

	default:
		return false, false
	}
}
