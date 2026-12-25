package k8s

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

const (
	sandboxControlRPCMaxBody = 64 << 10
	sandboxExecListMaxBody   = 512 << 10
	sandboxControlRPCTimeout = 5 * time.Second
	sandboxExecSubmitTimeout = time.Duration(daemonv1.ExecSubmitTimeoutSeconds) * time.Second
	sandboxExecWaitHeadroom  = 5 * time.Second
	sandboxLogSliceTimeout   = 15 * time.Second
	sandboxDialTimeout       = 3 * time.Second
)

var (
	ErrSandboxTLSNotConfigured  = errors.New("sandbox TLS trust not configured")
	ErrSandboxPodNotFound       = errors.New("sandbox Pod not found in Kubernetes")
	ErrSandboxOwnershipMismatch = errors.New("sandbox Pod ownership labels mismatch")
	ErrSandboxPodUIDMismatch    = errors.New("sandbox Pod UID does not match expected UID")
	ErrSandboxPodNotRunning     = errors.New("sandbox Pod is not live and Running")
	ErrSandboxTLSIdentity       = errors.New("sandbox daemon TLS certificate or identity verification failed")
	ErrSandboxDaemonUnreachable = errors.New("sandbox daemon unreachable")
	ErrSandboxDaemonTimeout     = errors.New("sandbox daemon request timed out")
	ErrSandboxIdentityInvalid   = errors.New("sandbox daemon response identity, protocol, or payload invalid")
	ErrSandboxPreDialFailed     = errors.New("sandbox pre-dial K8s verification failed before contacting daemon")
	ErrSandboxSecretInvalid     = errors.New("sandbox instance Secret missing, mismatched, or tampered")

	errPeerCertRejected = errors.New("peer certificate identity mismatch")
)

type preDialError struct {
	err error
}

func (e preDialError) Error() string { return e.err.Error() }
func (e preDialError) Unwrap() error { return e.err }
func (e preDialError) Is(target error) bool {
	return target == ErrSandboxPreDialFailed
}

// SandboxReadyExpectation freezes the exact A2/B1 readiness contract parameters CP
// must verify before marking a Sandbox ready.
type SandboxReadyExpectation struct {
	SandboxID          string
	PodUID             string
	Network            string
	DeadlineAt         time.Time
	IdleTimeoutSeconds int
}

// SandboxGatewayExecCredentials carries per-exec mTLS gateway injection headers.
type SandboxGatewayExecCredentials struct {
	URL   string
	Token string
}

// SandboxDaemonAPIError captures a structured non-2xx error envelope from the daemon.
type SandboxDaemonAPIError struct {
	StatusCode int
	Body       daemonv1.ErrorResponse
}

func (e *SandboxDaemonAPIError) Error() string {
	return fmt.Sprintf("sandbox daemon HTTP %d (%s): %s", e.StatusCode, e.Body.Code, e.Body.Message)
}

// VerifySandboxReady re-queries K8s for the live non-deleting Pod UID/IP, dials over
// isolated TLS 1.3 mTLS, validates echoed headers, and verifies the complete frozen
// readiness contract (workRoot, workspacePreexisting, deadlineAt, idleTimeoutSeconds).
func (a *SandboxAdapter) VerifySandboxReady(ctx context.Context, exp SandboxReadyExpectation) (daemonv1.ReadyResponse, error) {
	if exp.DeadlineAt.IsZero() || exp.IdleTimeoutSeconds < daemonv1.MinIdleTimeoutSeconds {
		return daemonv1.ReadyResponse{}, errors.New("sandbox ready expectation requires valid deadlineAt and idleTimeoutSeconds")
	}
	wantNet := exp.Network
	if wantNet == "" {
		wantNet = daemonv1.NetworkNone
	}
	if !daemonv1.IsValidNetwork(wantNet) {
		return daemonv1.ReadyResponse{}, errors.New("sandbox ready expectation has invalid network mode")
	}
	var resp daemonv1.ReadyResponse
	if err := a.callDaemonJSON(ctx, exp.SandboxID, exp.PodUID, false, http.MethodGet, daemonv1.PathReady, nil, &resp); err != nil {
		return daemonv1.ReadyResponse{}, err
	}
	if resp.ProtocolVersion != daemonv1.ProtocolVersion ||
		resp.SandboxID != exp.SandboxID ||
		resp.PodUID != exp.PodUID ||
		resp.DaemonVersion == "" ||
		resp.Lifecycle != daemonv1.LifecycleRunning ||
		resp.WorkRoot != daemonv1.MountWorkRoot ||
		resp.WorkspacePreexisting ||
		resp.IdleTimeoutSeconds != exp.IdleTimeoutSeconds ||
		resp.DeadlineAt != daemonv1.FormatTimestamp(exp.DeadlineAt) ||
		!isValidRFC3339(resp.IdleSince) ||
		!isValidRFC3339(resp.ServerTime) {
		return daemonv1.ReadyResponse{}, fmt.Errorf("%w: ready payload violated frozen contract", ErrSandboxIdentityInvalid)
	}
	// Explicit B1/B2 capability negotiation: legacy A2-A5 daemons omitting
	// network/gatewayInjectionSupported remain compatible ONLY with network="none";
	// all other modes require exact network and gatewayInjectionSupported match.
	wantGateway := daemonv1.NetworkRequiresGateway(wantNet)
	if wantNet == daemonv1.NetworkNone {
		if (resp.Network != "" && resp.Network != daemonv1.NetworkNone) || resp.GatewayInjectionSupported {
			return daemonv1.ReadyResponse{}, fmt.Errorf("%w: daemon network capability mismatch for offline sandbox", ErrSandboxIdentityInvalid)
		}
	} else {
		if resp.Network != wantNet || resp.GatewayInjectionSupported != wantGateway {
			return daemonv1.ReadyResponse{}, fmt.Errorf("%w: daemon network or gateway injection capability mismatch", ErrSandboxIdentityInvalid)
		}
	}
	return resp, nil
}

// GetSandboxDaemonStatus queries GET /v1/status after re-verifying live K8s Pod UID and IP.
func (a *SandboxAdapter) GetSandboxDaemonStatus(ctx context.Context, sandboxID, expectedPodUID string) (daemonv1.StatusResponse, error) {
	var resp daemonv1.StatusResponse
	if err := a.callDaemonJSON(ctx, sandboxID, expectedPodUID, false, http.MethodGet, daemonv1.PathStatus, nil, &resp); err != nil {
		return daemonv1.StatusResponse{}, err
	}
	if resp.Lifecycle == "" || !isValidRFC3339(resp.IdleSince) || !isValidRFC3339(resp.DeadlineAt) || !isValidRFC3339(resp.ServerTime) {
		return daemonv1.StatusResponse{}, fmt.Errorf("%w: incomplete status payload", ErrSandboxIdentityInvalid)
	}
	return resp, nil
}

// IdleFenceSandbox invokes POST /v1/lifecycle/idle-fence after re-verifying live K8s Pod UID and IP
// via the isolated cleanup budget so heavy provisioning cannot starve idle reclamation.
func (a *SandboxAdapter) IdleFenceSandbox(ctx context.Context, sandboxID, expectedPodUID string) (daemonv1.IdleFenceResponse, error) {
	var resp daemonv1.IdleFenceResponse
	if err := a.callDaemonJSON(ctx, sandboxID, expectedPodUID, true, http.MethodPost, daemonv1.PathIdleFence, struct{}{}, &resp); err != nil {
		return daemonv1.IdleFenceResponse{}, err
	}
	if !resp.Fenced || resp.Reason == "" || !isValidRFC3339(resp.FencedAt) || !isValidRFC3339(resp.IdleSince) {
		return daemonv1.IdleFenceResponse{}, fmt.Errorf("%w: incomplete idle-fence payload", ErrSandboxIdentityInvalid)
	}
	return resp, nil
}

// StopSandboxDaemon invokes POST /v1/lifecycle/stop after re-verifying live K8s Pod UID and IP
// via the isolated cleanup budget so heavy provisioning cannot starve explicit stop/reclamation.
func (a *SandboxAdapter) StopSandboxDaemon(ctx context.Context, sandboxID, expectedPodUID string, req daemonv1.StopRequest) (daemonv1.StopResponse, error) {
	if !daemonv1.IsValidStopReason(req.Reason) {
		return daemonv1.StopResponse{}, errors.New("invalid sandbox stop reason")
	}
	var resp daemonv1.StopResponse
	if err := a.callDaemonJSON(ctx, sandboxID, expectedPodUID, true, http.MethodPost, daemonv1.PathStop, req, &resp); err != nil {
		return daemonv1.StopResponse{}, err
	}
	if !resp.Accepted || resp.Lifecycle == "" || resp.Reason == "" || !isValidRFC3339(resp.StoppedAt) {
		return daemonv1.StopResponse{}, fmt.Errorf("%w: incomplete stop payload", ErrSandboxIdentityInvalid)
	}
	return resp, nil
}

// SandboxUploadStreamRequest carries validated inputs for streaming POST /v1/uploads/{uploadKey}.
type SandboxUploadStreamRequest struct {
	SandboxID        string
	ExpectedPodUID   string
	UploadKey        string
	Mode             string
	Target           string
	ContentSHA256    string
	ContentType      string
	UploadDeadlineAt time.Time
	MaxDuration      time.Duration
	IdleTimeout      time.Duration
	Body             io.Reader
}

// SandboxExportStream holds verified streaming export headers and body from the daemon.
// Caller MUST close Body to release the underlying connection and transport.
type SandboxExportStream struct {
	ContentType  string
	ExportFormat string
	Source       string
	Body         io.ReadCloser
}

// SandboxExecLogSlice holds a verified binary log slice and metadata from the daemon.
type SandboxExecLogSlice struct {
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

// SubmitSandboxExec sends POST /v1/execs with a bounded 10s acceptance budget,
// non-replayable body, mTLS/UID verification, optional per-exec mTLS gateway
// headers (only when req.InjectGateway is true), and strict ExecState validation.
func (a *SandboxAdapter) SubmitSandboxExec(ctx context.Context, sandboxID, expectedPodUID string, req daemonv1.ExecRequest, gwCreds *SandboxGatewayExecCredentials) (daemonv1.ExecState, int, error) {
	if !daemonv1.IsValidExecID(req.ExecID) || !daemonv1.IsValidKey(req.OpKey) || !daemonv1.IsValidRequestFingerprint(req.RequestFingerprint) {
		return daemonv1.ExecState{}, 0, preDialError{err: errors.New("invalid exec request identity")}
	}
	var extraHeaders http.Header
	if req.InjectGateway {
		if gwCreds == nil || daemonv1.ValidateGatewayExecCredentials(gwCreds.URL, gwCreds.Token) != nil {
			return daemonv1.ExecState{}, 0, preDialError{err: errors.New("missing or invalid gateway exec credentials")}
		}
		extraHeaders = http.Header{
			daemonv1.HeaderGatewayURL:   []string{gwCreds.URL},
			daemonv1.HeaderGatewayToken: []string{gwCreds.Token},
		}
	} else if gwCreds != nil {
		return daemonv1.ExecState{}, 0, preDialError{err: errors.New("gateway exec credentials must not be supplied when injectGateway is false")}
	}
	var resp daemonv1.ExecState
	status, err := a.callDaemonJSONWithOptions(ctx, sandboxID, expectedPodUID, false, http.MethodPost, daemonv1.PathExecs, req, extraHeaders, sandboxExecSubmitTimeout, sandboxControlRPCMaxBody, true, false, &resp)
	if err != nil {
		return daemonv1.ExecState{}, status, err
	}
	if status != http.StatusAccepted && status != http.StatusOK {
		return daemonv1.ExecState{}, status, fmt.Errorf("%w: unexpected submit exec status %d", ErrSandboxIdentityInvalid, status)
	}
	if err := validateExecStateWire(resp, req.ExecID); err != nil ||
		resp.OpKey != req.OpKey ||
		resp.RequestFingerprint != req.RequestFingerprint {
		return daemonv1.ExecState{}, status, fmt.Errorf("%w: invalid submit exec state", ErrSandboxIdentityInvalid)
	}
	return resp, status, nil
}

// ListSandboxExecs fetches the internal bounded metadata snapshot (GET /v1/execs,
// at most 256 items, 512 KiB max body) with ONE K8s Pod check and ONE mTLS RPC.
func (a *SandboxAdapter) ListSandboxExecs(ctx context.Context, sandboxID, expectedPodUID string, useCleanupBudget bool) ([]daemonv1.ExecState, error) {
	var resp daemonv1.ExecListResponse
	status, err := a.callDaemonJSONWithOptions(ctx, sandboxID, expectedPodUID, useCleanupBudget, http.MethodGet, daemonv1.PathExecs, nil, nil, sandboxControlRPCTimeout, sandboxExecListMaxBody, false, true, &resp)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%w: unexpected list execs status %d", ErrSandboxIdentityInvalid, status)
	}
	if len(resp.Items) > daemonv1.ExecMaxPerSandbox {
		return nil, fmt.Errorf("%w: daemon exec snapshot exceeded max count", ErrSandboxIdentityInvalid)
	}
	seen := make(map[string]struct{}, len(resp.Items))
	for _, item := range resp.Items {
		if err := validateExecStateWire(item, item.ExecID); err != nil {
			return nil, fmt.Errorf("%w: invalid exec item: %v", ErrSandboxIdentityInvalid, err)
		}
		if _, dup := seen[item.ExecID]; dup {
			return nil, fmt.Errorf("%w: duplicate execId in snapshot", ErrSandboxIdentityInvalid)
		}
		seen[item.ExecID] = struct{}{}
	}
	return resp.Items, nil
}

// GetSandboxExec queries GET /v1/execs/{execId} with optional bounded waitMs (0..30000)
// using a per-request deadline of waitMs + bounded headroom rather than the 5s control limit.
func (a *SandboxAdapter) GetSandboxExec(ctx context.Context, sandboxID, expectedPodUID, execID string, waitMs int, useCleanupBudget bool) (daemonv1.ExecState, error) {
	if !daemonv1.IsValidExecID(execID) || waitMs < 0 || waitMs > daemonv1.ExecMaxWaitMs {
		return daemonv1.ExecState{}, errors.New("invalid execId or waitMs")
	}
	path := daemonv1.ExecPath(execID)
	if waitMs > 0 {
		path += "?waitMs=" + strconv.Itoa(waitMs)
	}
	timeout := time.Duration(waitMs)*time.Millisecond + sandboxExecWaitHeadroom
	var resp daemonv1.ExecState
	status, err := a.callDaemonJSONWithOptions(ctx, sandboxID, expectedPodUID, useCleanupBudget, http.MethodGet, path, nil, nil, timeout, sandboxControlRPCMaxBody, false, true, &resp)
	if err != nil {
		return daemonv1.ExecState{}, err
	}
	if status != http.StatusOK {
		return daemonv1.ExecState{}, fmt.Errorf("%w: unexpected get exec status %d", ErrSandboxIdentityInvalid, status)
	}
	if err := validateExecStateWire(resp, execID); err != nil {
		return daemonv1.ExecState{}, fmt.Errorf("%w: %v", ErrSandboxIdentityInvalid, err)
	}
	return resp, nil
}

// FenceSandboxExecAbsent invokes POST /v1/execs/{execId}/fence-absent.
func (a *SandboxAdapter) FenceSandboxExecAbsent(ctx context.Context, sandboxID, expectedPodUID, execID string, useCleanupBudget bool) (daemonv1.ExecFenceAbsentResponse, error) {
	if !daemonv1.IsValidExecID(execID) {
		return daemonv1.ExecFenceAbsentResponse{}, errors.New("invalid execId")
	}
	var resp daemonv1.ExecFenceAbsentResponse
	if err := a.callDaemonJSON(ctx, sandboxID, expectedPodUID, useCleanupBudget, http.MethodPost, daemonv1.ExecFenceAbsentPath(execID), struct{}{}, &resp); err != nil {
		return daemonv1.ExecFenceAbsentResponse{}, err
	}
	if resp.Existed {
		if resp.Fenced || resp.Exec == nil {
			return daemonv1.ExecFenceAbsentResponse{}, fmt.Errorf("%w: invalid existed exec fence-absent payload", ErrSandboxIdentityInvalid)
		}
		if err := validateExecStateWire(*resp.Exec, execID); err != nil {
			return daemonv1.ExecFenceAbsentResponse{}, fmt.Errorf("%w: %v", ErrSandboxIdentityInvalid, err)
		}
	} else if !resp.Fenced || resp.Exec != nil {
		return daemonv1.ExecFenceAbsentResponse{}, fmt.Errorf("%w: invalid absent exec fence-absent payload", ErrSandboxIdentityInvalid)
	}
	return resp, nil
}

// KillSandboxExec invokes POST /v1/execs/{execId}/kill and returns the verified ExecState and HTTP status (200 or 202).
func (a *SandboxAdapter) KillSandboxExec(ctx context.Context, sandboxID, expectedPodUID, execID string, graceSec int) (daemonv1.ExecState, int, error) {
	if !daemonv1.IsValidExecID(execID) || graceSec < daemonv1.MinGracePeriodSeconds || graceSec > daemonv1.MaxGracePeriodSeconds {
		return daemonv1.ExecState{}, 0, errors.New("invalid execId or gracePeriodSeconds")
	}
	g := graceSec
	var resp daemonv1.ExecState
	status, err := a.callDaemonJSONWithOptions(ctx, sandboxID, expectedPodUID, false, http.MethodPost, daemonv1.ExecKillPath(execID), daemonv1.ExecKillRequest{GracePeriodSeconds: &g}, nil, sandboxControlRPCTimeout, sandboxControlRPCMaxBody, false, false, &resp)
	if err != nil {
		return daemonv1.ExecState{}, status, err
	}
	if status != http.StatusOK && status != http.StatusAccepted {
		return daemonv1.ExecState{}, status, fmt.Errorf("%w: unexpected kill exec status %d", ErrSandboxIdentityInvalid, status)
	}
	if err := validateExecStateWire(resp, execID); err != nil {
		return daemonv1.ExecState{}, status, fmt.Errorf("%w: %v", ErrSandboxIdentityInvalid, err)
	}
	return resp, status, nil
}

// The caller bounds size by maxBytes. Check EOF even for empty or chunked responses.
func readLogSliceBody(body io.Reader, size int64) ([]byte, error) {
	data := make([]byte, size)
	if _, err := io.ReadFull(body, data); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, fmt.Errorf("%w: short daemon log slice", ErrSandboxIdentityInvalid)
		}
		return nil, err
	}
	var extra [1]byte
	if _, err := io.ReadFull(body, extra[:]); err != io.EOF {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: excess daemon log slice bytes", ErrSandboxIdentityInvalid)
	}
	return data, nil
}

// ReadSandboxExecLogs fetches a single bounded binary log slice (up to 4 MiB), verifying
// mTLS identity, echoed headers, Content-Type, offset/total math, and X-AP-Slice-SHA256.
func (a *SandboxAdapter) ReadSandboxExecLogs(ctx context.Context, sandboxID, expectedPodUID, execID, stream string, offset, maxBytes int64) (SandboxExecLogSlice, error) {
	if !daemonv1.IsValidExecID(execID) || !daemonv1.IsValidLogStream(stream) || offset < 0 || maxBytes < 1 || maxBytes > daemonv1.LogMaxSliceBytes {
		return SandboxExecLogSlice{}, errors.New("invalid exec log slice parameters")
	}
	q := url.Values{}
	q.Set("stream", stream)
	q.Set("offset", strconv.FormatInt(offset, 10))
	q.Set("maxBytes", strconv.FormatInt(maxBytes, 10))
	path := daemonv1.ExecLogsPath(execID) + "?" + q.Encode()

	targetURL, trust, err := a.prepareDaemonDial(ctx, sandboxID, expectedPodUID, false, path)
	if err != nil {
		return SandboxExecLogSlice{}, preDialError{err: err}
	}

	callCtx, cancel := context.WithTimeout(ctx, sandboxLogSliceTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return SandboxExecLogSlice{}, fmt.Errorf("build daemon log request: %w", err)
	}
	setDaemonIdentityHeaders(req, sandboxID, expectedPodUID)

	transport := newDaemonTransport(sandboxID, trust, sandboxLogSliceTimeout, nil, nil)
	defer transport.CloseIdleConnections()
	httpClient := newDaemonHTTPClient(transport, sandboxLogSliceTimeout)

	resp, err := httpClient.Do(req)
	if err != nil {
		return SandboxExecLogSlice{}, classifyDaemonTransportErr(err, callCtx)
	}
	defer resp.Body.Close()

	if err := verifyDaemonResponseHeaders(resp, sandboxID, expectedPodUID); err != nil {
		return SandboxExecLogSlice{}, err
	}

	if resp.StatusCode != http.StatusOK {
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, sandboxControlRPCMaxBody+1))
		if readErr != nil {
			return SandboxExecLogSlice{}, classifyDaemonTransportErr(readErr, callCtx)
		}
		if len(raw) > sandboxControlRPCMaxBody {
			return SandboxExecLogSlice{}, fmt.Errorf("%w: daemon log error response exceeded limit", ErrSandboxIdentityInvalid)
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return SandboxExecLogSlice{}, fmt.Errorf("%w: unexpected log slice status %d", ErrSandboxIdentityInvalid, resp.StatusCode)
		}
		return SandboxExecLogSlice{}, decodeDaemonErrorResponse(resp.StatusCode, raw)
	}

	ct, ok := singleRespHeader(resp.Header, "Content-Type")
	if !ok {
		return SandboxExecLogSlice{}, fmt.Errorf("%w: missing or duplicate log Content-Type", ErrSandboxIdentityInvalid)
	}
	mediaType, _, parseErr := mime.ParseMediaType(ct)
	if parseErr != nil || mediaType != daemonv1.ContentTypeOctetStream {
		return SandboxExecLogSlice{}, fmt.Errorf("%w: invalid log Content-Type", ErrSandboxIdentityInvalid)
	}

	gotStream, ok1 := singleRespHeader(resp.Header, daemonv1.HeaderStream)
	gotSrc, ok2 := singleRespHeader(resp.Header, daemonv1.HeaderSource)
	gotOffStr, ok3 := singleRespHeader(resp.Header, daemonv1.HeaderOffset)
	gotNextStr, ok4 := singleRespHeader(resp.Header, daemonv1.HeaderNextOffset)
	gotTotalStr, ok5 := singleRespHeader(resp.Header, daemonv1.HeaderTotalBytes)
	gotEmitStr, ok6 := singleRespHeader(resp.Header, daemonv1.HeaderEmittedBytes)
	gotTruncStr, ok7 := singleRespHeader(resp.Header, daemonv1.HeaderTruncated)
	gotEOFStr, ok8 := singleRespHeader(resp.Header, daemonv1.HeaderEOF)
	gotSHA, ok9 := singleRespHeader(resp.Header, daemonv1.HeaderSliceSHA256)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || !ok7 || !ok8 || !ok9 ||
		gotStream != stream || gotSrc != daemonv1.SourceSandbox || !daemonv1.IsValidSHA256Hex(gotSHA) {
		return SandboxExecLogSlice{}, fmt.Errorf("%w: missing or invalid log slice headers", ErrSandboxIdentityInvalid)
	}

	gotOff, err1 := strconv.ParseInt(gotOffStr, 10, 64)
	gotNext, err2 := strconv.ParseInt(gotNextStr, 10, 64)
	gotTotal, err3 := strconv.ParseInt(gotTotalStr, 10, 64)
	gotEmit, err4 := strconv.ParseInt(gotEmitStr, 10, 64)
	gotTrunc, err5 := strconv.ParseBool(gotTruncStr)
	gotEOF, err6 := strconv.ParseBool(gotEOFStr)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil || err6 != nil {
		return SandboxExecLogSlice{}, fmt.Errorf("%w: malformed log slice header integers/booleans", ErrSandboxIdentityInvalid)
	}

	if gotOff != offset || gotNext < offset || gotNext-offset > maxBytes || gotTotal < gotNext || gotEmit < gotTotal {
		return SandboxExecLogSlice{}, fmt.Errorf("%w: inconsistent log slice offsets or totals", ErrSandboxIdentityInvalid)
	}
	data, err := readLogSliceBody(resp.Body, gotNext-offset)
	if err != nil {
		if errors.Is(err, ErrSandboxIdentityInvalid) {
			return SandboxExecLogSlice{}, err
		}
		return SandboxExecLogSlice{}, classifyDaemonTransportErr(err, callCtx)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != gotSHA {
		return SandboxExecLogSlice{}, fmt.Errorf("%w: log slice SHA-256 digest mismatch", ErrSandboxIdentityInvalid)
	}
	return SandboxExecLogSlice{
		Stream:       gotStream,
		Offset:       gotOff,
		NextOffset:   gotNext,
		TotalBytes:   gotTotal,
		EmittedBytes: gotEmit,
		Truncated:    gotTrunc,
		EOF:          gotEOF,
		SliceSHA256:  gotSHA,
		Source:       gotSrc,
		Data:         data,
	}, nil
}

// GetSandboxUpload queries GET /v1/uploads/{uploadKey} after re-verifying live K8s Pod UID and IP.
func (a *SandboxAdapter) GetSandboxUpload(ctx context.Context, sandboxID, expectedPodUID, uploadKey string, useCleanupBudget bool) (daemonv1.UploadState, error) {
	if !daemonv1.IsValidKey(uploadKey) {
		return daemonv1.UploadState{}, errors.New("invalid uploadKey")
	}
	var resp daemonv1.UploadState
	if err := a.callDaemonJSON(ctx, sandboxID, expectedPodUID, useCleanupBudget, http.MethodGet, daemonv1.UploadPath(uploadKey), nil, &resp); err != nil {
		return daemonv1.UploadState{}, err
	}
	if err := validateUploadStateWire(resp, uploadKey); err != nil {
		return daemonv1.UploadState{}, fmt.Errorf("%w: %v", ErrSandboxIdentityInvalid, err)
	}
	return resp, nil
}

// FenceSandboxUploadAbsent invokes POST /v1/uploads/{uploadKey}/fence-absent after
// re-verifying live K8s Pod UID and IP.
func (a *SandboxAdapter) FenceSandboxUploadAbsent(ctx context.Context, sandboxID, expectedPodUID, uploadKey string, useCleanupBudget bool) (daemonv1.UploadFenceAbsentResponse, error) {
	if !daemonv1.IsValidKey(uploadKey) {
		return daemonv1.UploadFenceAbsentResponse{}, errors.New("invalid uploadKey")
	}
	var resp daemonv1.UploadFenceAbsentResponse
	if err := a.callDaemonJSON(ctx, sandboxID, expectedPodUID, useCleanupBudget, http.MethodPost, daemonv1.UploadFenceAbsentPath(uploadKey), struct{}{}, &resp); err != nil {
		return daemonv1.UploadFenceAbsentResponse{}, err
	}
	if resp.Existed {
		if resp.Fenced || resp.Upload == nil {
			return daemonv1.UploadFenceAbsentResponse{}, fmt.Errorf("%w: invalid existed fence-absent payload", ErrSandboxIdentityInvalid)
		}
		if err := validateUploadStateWire(*resp.Upload, uploadKey); err != nil {
			return daemonv1.UploadFenceAbsentResponse{}, fmt.Errorf("%w: %v", ErrSandboxIdentityInvalid, err)
		}
	} else if !resp.Fenced || resp.Upload != nil {
		return daemonv1.UploadFenceAbsentResponse{}, fmt.Errorf("%w: invalid absent fence-absent payload", ErrSandboxIdentityInvalid)
	}
	return resp, nil
}

// StreamSandboxUpload streams a raw upload body directly to the K8s-verified daemon
// without buffering to disk, forwarding Caller auth, or hitting the 5s control RPC timeout.
// Write direction enforces idleTimeout per chunk; read direction waits up to the total
// upload budget while the body is still being uploaded, then tightens to idleTimeout
// after body EOF for receipt delivery.
func (a *SandboxAdapter) StreamSandboxUpload(ctx context.Context, req SandboxUploadStreamRequest) (daemonv1.UploadState, int, error) {
	if !daemonv1.IsValidKey(req.UploadKey) || req.Body == nil {
		return daemonv1.UploadState{}, 0, errors.New("valid uploadKey and body are required")
	}
	targetURL, trust, err := a.prepareDaemonDial(ctx, req.SandboxID, req.ExpectedPodUID, false, daemonv1.UploadPath(req.UploadKey))
	if err != nil {
		return daemonv1.UploadState{}, 0, preDialError{err: err}
	}

	idleTimeout := req.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = time.Duration(daemonv1.UploadIdleTimeoutSeconds) * time.Second
	}
	maxDur := req.MaxDuration
	if maxDur <= 0 {
		if req.Mode == daemonv1.UploadModeFile {
			maxDur = time.Duration(daemonv1.UploadFileTimeoutSeconds) * time.Second
		} else {
			maxDur = time.Duration(daemonv1.UploadDirTimeoutSeconds) * time.Second
		}
	}
	callBudget := maxDur + 5*time.Second
	callCtx, cancel := context.WithTimeout(ctx, callBudget)
	defer cancel()

	handshakeDone := &atomic.Bool{}
	absDeadline := time.Now().Add(callBudget)

	var (
		connMu     sync.Mutex
		activeConn *idleDeadlineConn
	)
	transport := newDaemonTransport(req.SandboxID, trust, 0, handshakeDone, func(c net.Conn) net.Conn {
		ic := &idleDeadlineConn{
			Conn:          c,
			mode:          connIdleUpload,
			handshakeDone: handshakeDone,
			idleTimeout:   idleTimeout,
			absDeadline:   absDeadline,
		}
		connMu.Lock()
		activeConn = ic
		connMu.Unlock()
		return ic
	})
	defer transport.CloseIdleConnections()

	closeActiveConn := func() {
		connMu.Lock()
		ic := activeConn
		connMu.Unlock()
		if ic != nil {
			_ = ic.Conn.Close()
		}
	}

	gBody := newGuardedUploadBody(req.Body)
	httpClient := newDaemonHTTPClient(transport, 0)
	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, targetURL, gBody)
	if err != nil {
		return daemonv1.UploadState{}, 0, fmt.Errorf("build daemon upload request: %w", err)
	}
	defer gBody.abortAndWait(cancel, closeActiveConn)
	httpReq.ContentLength = -1
	httpReq.GetBody = nil
	setDaemonIdentityHeaders(httpReq, req.SandboxID, req.ExpectedPodUID)
	httpReq.Header.Set("Content-Type", req.ContentType)
	httpReq.Header.Set(daemonv1.HeaderUploadMode, req.Mode)
	httpReq.Header.Set(daemonv1.HeaderUploadTarget, req.Target)
	httpReq.Header.Set(daemonv1.HeaderContentSHA256, req.ContentSHA256)
	httpReq.Header.Set(daemonv1.HeaderUploadDeadline, daemonv1.FormatTimestamp(req.UploadDeadlineAt))

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return daemonv1.UploadState{}, 0, classifyDaemonTransportErr(err, callCtx)
	}
	defer resp.Body.Close()

	if err := verifyDaemonResponseHeaders(resp, req.SandboxID, req.ExpectedPodUID); err != nil {
		return daemonv1.UploadState{}, 0, err
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, sandboxControlRPCMaxBody+1))
	if err != nil {
		return daemonv1.UploadState{}, 0, classifyDaemonTransportErr(err, callCtx)
	}
	if len(raw) > sandboxControlRPCMaxBody {
		return daemonv1.UploadState{}, 0, fmt.Errorf("%w: daemon response exceeded limit", ErrSandboxIdentityInvalid)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return daemonv1.UploadState{}, resp.StatusCode, decodeDaemonErrorResponse(resp.StatusCode, raw)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return daemonv1.UploadState{}, resp.StatusCode, fmt.Errorf("%w: unexpected upload status %d", ErrSandboxIdentityInvalid, resp.StatusCode)
	}

	var receipt daemonv1.UploadState
	if err := decodeDaemonJSONObject(raw, &receipt); err != nil {
		return daemonv1.UploadState{}, resp.StatusCode, err
	}
	if err := validateUploadStateWire(receipt, req.UploadKey); err != nil ||
		receipt.Mode != req.Mode ||
		receipt.Target != req.Target ||
		receipt.ContentSHA256 != req.ContentSHA256 ||
		receipt.Status != daemonv1.UploadStatusCommitted {
		return daemonv1.UploadState{}, resp.StatusCode, fmt.Errorf("%w: invalid committed upload receipt", ErrSandboxIdentityInvalid)
	}
	return receipt, resp.StatusCode, nil
}

// StreamSandboxExport opens a verified streaming multipart/mixed export response
// from the K8s-verified daemon. Preflight header wait and streaming reads share the
// total maxDuration budget; streaming reads enforce idleTimeout per chunk.
func (a *SandboxAdapter) StreamSandboxExport(ctx context.Context, sandboxID, expectedPodUID string, req daemonv1.ExportRequest, maxDuration, idleTimeout time.Duration) (*SandboxExportStream, error) {
	targetURL, trust, err := a.prepareDaemonDial(ctx, sandboxID, expectedPodUID, false, daemonv1.PathExports)
	if err != nil {
		return nil, preDialError{err: err}
	}
	encoded, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal daemon export request: %w", err)
	}
	if idleTimeout <= 0 {
		idleTimeout = time.Duration(daemonv1.ExportIdleTimeoutSeconds) * time.Second
	}
	if maxDuration <= 0 {
		maxDuration = time.Duration(daemonv1.ExportTimeoutSeconds) * time.Second
	}

	callCtx, cancel := context.WithTimeout(ctx, maxDuration)
	handshakeDone := &atomic.Bool{}
	idleArmed := &atomic.Bool{}
	absDeadline := time.Now().Add(maxDuration)
	var (
		connMu     sync.Mutex
		activeConn *idleDeadlineConn
	)
	// During daemon export preflight (up to 20k entries), waiting for the first
	// response header is bounded by the total export budget (maxDuration), NOT the
	// 30s streaming idle timeout; streaming read idle starts once 200 headers arrive.
	transport := newDaemonTransport(sandboxID, trust, 0, handshakeDone, func(c net.Conn) net.Conn {
		ic := &idleDeadlineConn{
			Conn:          c,
			mode:          connIdleExport,
			handshakeDone: handshakeDone,
			idleArmed:     idleArmed,
			idleTimeout:   idleTimeout,
			absDeadline:   absDeadline,
		}
		connMu.Lock()
		activeConn = ic
		connMu.Unlock()
		return ic
	})
	cleanupOnErr := func() {
		cancel()
		transport.CloseIdleConnections()
	}

	httpClient := newDaemonHTTPClient(transport, 0)
	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, targetURL, bytes.NewReader(encoded))
	if err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("build daemon export request: %w", err)
	}
	setDaemonIdentityHeaders(httpReq, sandboxID, expectedPodUID)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		cleanupOnErr()
		return nil, classifyDaemonTransportErr(err, callCtx)
	}

	if err := verifyDaemonResponseHeaders(resp, sandboxID, expectedPodUID); err != nil {
		_ = resp.Body.Close()
		cleanupOnErr()
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, sandboxControlRPCMaxBody+1))
		_ = resp.Body.Close()
		cleanupOnErr()
		if readErr != nil {
			return nil, classifyDaemonTransportErr(readErr, callCtx)
		}
		if len(raw) > sandboxControlRPCMaxBody {
			return nil, fmt.Errorf("%w: daemon error response exceeded limit", ErrSandboxIdentityInvalid)
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil, fmt.Errorf("%w: unexpected export status %d", ErrSandboxIdentityInvalid, resp.StatusCode)
		}
		return nil, decodeDaemonErrorResponse(resp.StatusCode, raw)
	}

	ct, ok := singleRespHeader(resp.Header, "Content-Type")
	if !ok {
		_ = resp.Body.Close()
		cleanupOnErr()
		return nil, fmt.Errorf("%w: missing or duplicate export Content-Type", ErrSandboxIdentityInvalid)
	}
	mediaType, params, parseErr := mime.ParseMediaType(ct)
	if parseErr != nil || mediaType != "multipart/mixed" || params["boundary"] == "" {
		_ = resp.Body.Close()
		cleanupOnErr()
		return nil, fmt.Errorf("%w: invalid export Content-Type", ErrSandboxIdentityInvalid)
	}
	exportFmt, ok := singleRespHeader(resp.Header, daemonv1.HeaderExportFormat)
	if !ok || exportFmt != daemonv1.ExportHeaderFormatV1 {
		_ = resp.Body.Close()
		cleanupOnErr()
		return nil, fmt.Errorf("%w: invalid export format header", ErrSandboxIdentityInvalid)
	}
	exportSrc, ok := singleRespHeader(resp.Header, daemonv1.HeaderSource)
	if !ok || exportSrc != daemonv1.SourceSandbox {
		_ = resp.Body.Close()
		cleanupOnErr()
		return nil, fmt.Errorf("%w: invalid export source header", ErrSandboxIdentityInvalid)
	}

	// Response headers verified: arm per-chunk streaming read idle deadline now.
	idleArmed.Store(true)
	connMu.Lock()
	ic := activeConn
	connMu.Unlock()
	if ic != nil && handshakeDone.Load() {
		_ = ic.Conn.SetReadDeadline(ic.nextIdleDeadline())
	}

	return &SandboxExportStream{
		ContentType:  ct,
		ExportFormat: exportFmt,
		Source:       exportSrc,
		Body: &exportStreamBody{
			rc:        resp.Body,
			transport: transport,
			cancel:    cancel,
		},
	}, nil
}

func (a *SandboxAdapter) prepareDaemonDial(ctx context.Context, sandboxID, expectedPodUID string, useCleanupBudget bool, path string) (string, *sandboxTrust, error) {
	if !daemonv1.IsValidSandboxID(sandboxID) || expectedPodUID == "" {
		return "", nil, errors.New("valid sandboxId and expectedPodUID are required")
	}
	a.mu.RLock()
	trust := a.trust
	a.mu.RUnlock()
	if trust == nil {
		return "", nil, ErrSandboxTLSNotConfigured
	}

	// Re-query K8s before dialing (provision budget for Ready/Status/Stream, cleanup
	// budget for IdleFence/Stop/Recovery); refuse deleting or terminated Pods even if Phase is Running.
	var (
		obs ObservedPod
		err error
	)
	if useCleanupBudget {
		obs, err = a.GetSandboxPodForCleanup(ctx, sandboxID)
	} else {
		obs, err = a.GetSandboxPod(ctx, sandboxID)
	}
	if err != nil {
		return "", nil, err
	}
	if !obs.Exists {
		return "", nil, ErrSandboxPodNotFound
	}
	if !obs.Owned {
		return "", nil, ErrSandboxOwnershipMismatch
	}
	if obs.UID != expectedPodUID {
		return "", nil, ErrSandboxPodUIDMismatch
	}
	if obs.Deleting || obs.ContainerTerminated || obs.Phase != PodPhaseRunning || obs.IP == "" {
		return "", nil, fmt.Errorf("%w: phase=%s deleting=%v terminated=%v", ErrSandboxPodNotRunning, obs.Phase, obs.Deleting, obs.ContainerTerminated)
	}
	if net.ParseIP(obs.IP) == nil {
		return "", nil, fmt.Errorf("%w: invalid K8s Pod IP", ErrSandboxPodNotRunning)
	}

	port := daemonv1.ListenPort
	if a.daemonPortOverride > 0 {
		port = a.daemonPortOverride
	}
	return "https://" + net.JoinHostPort(obs.IP, strconv.Itoa(port)) + path, trust, nil
}

func newDaemonTransport(sandboxID string, trust *sandboxTrust, responseHeaderTimeout time.Duration, handshakeDone *atomic.Bool, wrapConn func(net.Conn) net.Conn) *http.Transport {
	wantSPIFFE := daemonv1.InstanceSPIFFE(sandboxID)
	dialer := &net.Dialer{Timeout: sandboxDialTimeout}
	dialCtx := dialer.DialContext
	if wrapConn != nil {
		dialCtx = func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return wrapConn(c), nil
		}
	}
	return &http.Transport{
		Proxy:                 nil,
		DisableKeepAlives:     true,
		ForceAttemptHTTP2:     false,
		TLSHandshakeTimeout:   sandboxDialTimeout,
		ResponseHeaderTimeout: responseHeaderTimeout,
		DialContext:           dialCtx,
		TLSClientConfig: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			ServerName:   daemonv1.InstanceSNI(sandboxID),
			RootCAs:      trust.serverRoots,
			Certificates: []tls.Certificate{trust.cpLeaf},
			VerifyPeerCertificate: func(_ [][]byte, verifiedChains [][]*x509.Certificate) error {
				if len(verifiedChains) == 0 || len(verifiedChains[0]) == 0 {
					return errPeerCertRejected
				}
				if err := daemonv1.VerifyPeerIdentity(verifiedChains[0][0], wantSPIFFE, x509.ExtKeyUsageServerAuth); err != nil {
					return errPeerCertRejected
				}
				if handshakeDone != nil {
					handshakeDone.Store(true)
				}
				return nil
			},
		},
	}
}

func newDaemonHTTPClient(transport *http.Transport, timeout time.Duration) *http.Client {
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("redirects from sandbox daemon are forbidden")
		},
	}
}

func setDaemonIdentityHeaders(req *http.Request, sandboxID, expectedPodUID string) {
	req.Header.Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
	req.Header.Set(daemonv1.HeaderSandboxID, sandboxID)
	req.Header.Set(daemonv1.HeaderPodUID, expectedPodUID)
}

func singleRespHeader(h http.Header, key string) (string, bool) {
	vals := h.Values(key)
	if len(vals) != 1 {
		return "", false
	}
	return vals[0], true
}

func verifyDaemonResponseHeaders(resp *http.Response, sandboxID, expectedPodUID string) error {
	proto, ok1 := singleRespHeader(resp.Header, daemonv1.HeaderProtocol)
	gotID, ok2 := singleRespHeader(resp.Header, daemonv1.HeaderSandboxID)
	gotUID, ok3 := singleRespHeader(resp.Header, daemonv1.HeaderPodUID)
	if !ok1 || !ok2 || !ok3 || proto != daemonv1.ProtocolVersion || gotID != sandboxID || gotUID != expectedPodUID {
		return fmt.Errorf("%w: response headers did not match expected instance/pod/protocol", ErrSandboxIdentityInvalid)
	}
	return nil
}

func decodeDaemonErrorResponse(statusCode int, raw []byte) error {
	var apiErr daemonv1.ErrorResponse
	if err := json.Unmarshal(raw, &apiErr); err != nil || apiErr.Code == "" {
		return &SandboxDaemonAPIError{
			StatusCode: statusCode,
			Body: daemonv1.ErrorResponse{
				Code:    "INVALID_RESPONSE",
				Message: "non-JSON error response from sandbox daemon",
			},
		}
	}
	return &SandboxDaemonAPIError{StatusCode: statusCode, Body: apiErr}
}

func decodeDaemonJSONObject(raw []byte, out any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] != '{' {
		return fmt.Errorf("%w: expected non-null JSON object response", ErrSandboxIdentityInvalid)
	}
	if out != nil {
		if err := json.Unmarshal(trimmed, out); err != nil {
			return fmt.Errorf("%w: invalid JSON response", ErrSandboxIdentityInvalid)
		}
	}
	return nil
}

func validateUploadStateWire(state daemonv1.UploadState, wantKey string) error {
	if state.UploadKey != wantKey {
		return errors.New("uploadKey mismatch")
	}
	if !daemonv1.IsValidUploadMode(state.Mode) {
		return errors.New("invalid upload mode")
	}
	normTarget, err := daemonv1.NormalizeUploadTarget(state.Mode, state.Target)
	if err != nil || normTarget != state.Target {
		return errors.New("invalid upload target")
	}
	if !daemonv1.IsValidSHA256Hex(state.ContentSHA256) {
		return errors.New("invalid contentSha256")
	}
	if state.Source != daemonv1.SourceSandbox {
		return errors.New("invalid upload source")
	}
	if state.CompressedBytes < 0 || state.UncompressedBytes < 0 || state.EntryCount < 0 {
		return errors.New("negative upload counters")
	}
	switch state.Status {
	case daemonv1.UploadStatusCommitted:
		if state.CommittedAt == nil || !isValidRFC3339(*state.CommittedAt) {
			return errors.New("committed upload missing valid committedAt")
		}
		if state.ErrorCode != nil && *state.ErrorCode != "" {
			return errors.New("committed upload must not carry errorCode")
		}
		if state.Mode == daemonv1.UploadModeFile {
			if state.EntryCount != 1 || state.CompressedBytes != state.UncompressedBytes {
				return errors.New("invalid file upload counters")
			}
		} else if state.CompressedBytes == 0 {
			return errors.New("directory upload missing compressedBytes")
		}
		return nil
	case daemonv1.UploadStatusFailed:
		if state.CommittedAt != nil && *state.CommittedAt != "" {
			return errors.New("failed upload must not carry committedAt")
		}
		if state.ErrorCode == nil || !daemonv1.IsKnownUploadFailureCode(*state.ErrorCode) {
			return errors.New("failed upload missing recognized errorCode")
		}
		return nil
	case daemonv1.UploadStatusReceiving:
		if state.CommittedAt != nil && *state.CommittedAt != "" {
			return errors.New("receiving upload must not carry committedAt")
		}
		if state.ErrorCode != nil && *state.ErrorCode != "" {
			return errors.New("receiving upload must not carry errorCode")
		}
		return nil
	default:
		return errors.New("unknown upload status")
	}
}

func classifyDaemonTransportErr(err error, callCtx context.Context) error {
	if isTLSIdentityError(err) {
		return ErrSandboxTLSIdentity
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(callCtx.Err(), context.DeadlineExceeded) {
		return ErrSandboxDaemonTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return ErrSandboxDaemonTimeout
	}
	return ErrSandboxDaemonUnreachable
}

type uploadReadAborter interface {
	AbortRead()
}

// guardedUploadBody wraps a streaming upload body as an io.ReadCloser so
// http.Transport never buffers/replays it AND so an early daemon response
// (e.g. 409 BUSY/TARGET_EXISTS) cleanly stops writeLoop from racing r.Body
// after the HTTP handler returns.
type guardedUploadBody struct {
	r         io.Reader
	aborted   atomic.Bool
	closed    atomic.Bool
	closeOnce sync.Once
	closedCh  chan struct{}
}

func newGuardedUploadBody(r io.Reader) *guardedUploadBody {
	return &guardedUploadBody{
		r:        r,
		closedCh: make(chan struct{}),
	}
}

func (g *guardedUploadBody) Read(p []byte) (int, error) {
	if g.aborted.Load() {
		return 0, io.ErrClosedPipe
	}
	return g.r.Read(p)
}

func (g *guardedUploadBody) Close() error {
	g.closeOnce.Do(func() {
		g.closed.Store(true)
		close(g.closedCh)
	})
	return nil
}

func (g *guardedUploadBody) abortAndWait(cancel func(), closeConn func()) {
	if g.closed.Load() {
		return
	}
	g.aborted.Store(true)
	cancel()
	closeConn()
	if aborter, ok := g.r.(uploadReadAborter); ok {
		aborter.AbortRead()
	}
	// Always bound the wait even when AbortRead is implemented, because underlying
	// ResponseWriters (e.g. HTTP/2 or test recorders) may not support SetReadDeadline.
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-g.closedCh:
	case <-timer.C:
	}
}

type connIdleMode uint8

const (
	connIdleUpload connIdleMode = iota + 1
	connIdleExport
)

type idleDeadlineConn struct {
	net.Conn
	mode          connIdleMode
	handshakeDone *atomic.Bool
	idleArmed     *atomic.Bool
	idleTimeout   time.Duration
	absDeadline   time.Time
}

func (c *idleDeadlineConn) nextIdleDeadline() time.Time {
	d := time.Now().Add(c.idleTimeout)
	if c.absDeadline.Before(d) {
		return c.absDeadline
	}
	return d
}

func (c *idleDeadlineConn) Read(p []byte) (int, error) {
	if c.handshakeDone.Load() {
		if c.mode == connIdleUpload || (c.idleArmed != nil && !c.idleArmed.Load()) {
			// Upload receipt wait (including post-EOF fsync/commit) and export preflight
			// are bounded by the total request budget, NOT the 30s streaming idle timeout.
			_ = c.Conn.SetReadDeadline(c.absDeadline)
		} else {
			_ = c.Conn.SetReadDeadline(c.nextIdleDeadline())
		}
	}
	return c.Conn.Read(p)
}

func (c *idleDeadlineConn) Write(p []byte) (int, error) {
	if c.handshakeDone.Load() {
		_ = c.Conn.SetWriteDeadline(c.nextIdleDeadline())
	}
	return c.Conn.Write(p)
}

type exportStreamBody struct {
	rc        io.ReadCloser
	transport *http.Transport
	cancel    context.CancelFunc
	closed    atomic.Bool
}

func (e *exportStreamBody) Read(p []byte) (int, error) {
	return e.rc.Read(p)
}

func (e *exportStreamBody) Close() error {
	if !e.closed.CompareAndSwap(false, true) {
		return nil
	}
	err := e.rc.Close()
	e.cancel()
	e.transport.CloseIdleConnections()
	return err
}

func validateExecStateWire(state daemonv1.ExecState, wantExecID string) error {
	if state.ExecID != wantExecID {
		return errors.New("execId mismatch")
	}
	if !daemonv1.IsValidKey(state.OpKey) {
		return errors.New("invalid opKey")
	}
	if !daemonv1.IsValidRequestFingerprint(state.RequestFingerprint) {
		return errors.New("invalid requestFingerprint")
	}
	if !daemonv1.IsValidDaemonExecStatus(state.Status) {
		return errors.New("invalid exec status")
	}
	if state.Source != daemonv1.SourceSandbox {
		return errors.New("invalid exec source")
	}
	if state.StdoutBytes < 0 || state.StdoutRetainedBytes < 0 || state.StdoutRetainedBytes > state.StdoutBytes ||
		state.StderrBytes < 0 || state.StderrRetainedBytes < 0 || state.StderrRetainedBytes > state.StderrBytes {
		return errors.New("invalid exec log byte counters")
	}
	if state.ExitCode != nil && *state.ExitCode < 0 {
		return errors.New("negative exitCode")
	}
	if state.Signal != nil && *state.Signal <= 0 {
		return errors.New("non-positive signal")
	}
	if state.ExitCode != nil && state.Signal != nil {
		return errors.New("exec state cannot carry both exitCode and signal")
	}
	if state.TerminatedBy != nil && !daemonv1.IsValidTerminatedBy(*state.TerminatedBy) {
		return errors.New("invalid terminatedBy")
	}
	if state.StartedAt != nil && !isValidRFC3339(*state.StartedAt) {
		return errors.New("invalid startedAt")
	}
	if state.FinishedAt != nil && !isValidRFC3339(*state.FinishedAt) {
		return errors.New("invalid finishedAt")
	}
	if daemonv1.IsTerminalDaemonExecStatus(state.Status) {
		if state.FinishedAt == nil || state.ReapClean == nil {
			return errors.New("terminal exec state missing finishedAt or reapClean")
		}
	} else {
		if state.FinishedAt != nil || state.ReapClean != nil {
			return errors.New("non-terminal exec state must not carry finishedAt or reapClean")
		}
	}
	return nil
}

func (a *SandboxAdapter) callDaemonJSON(ctx context.Context, sandboxID, expectedPodUID string, useCleanupBudget bool, method, path string, reqBody any, out any) error {
	_, err := a.callDaemonJSONWithOptions(ctx, sandboxID, expectedPodUID, useCleanupBudget, method, path, reqBody, nil, sandboxControlRPCTimeout, sandboxControlRPCMaxBody, false, true, out)
	return err
}

func (a *SandboxAdapter) callDaemonJSONWithOptions(ctx context.Context, sandboxID, expectedPodUID string, useCleanupBudget bool, method, path string, reqBody any, extraHeaders http.Header, timeout time.Duration, maxRespBytes int64, tagPreDial bool, allowReplay bool, out any) (int, error) {
	targetURL, trust, err := a.prepareDaemonDial(ctx, sandboxID, expectedPodUID, useCleanupBudget, path)
	if err != nil {
		if tagPreDial {
			return 0, preDialError{err: err}
		}
		return 0, err
	}

	var bodyReader io.Reader
	var contentLen int64
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return 0, fmt.Errorf("marshal daemon request: %w", err)
		}
		contentLen = int64(len(encoded))
		if allowReplay {
			bodyReader = bytes.NewReader(encoded)
		} else {
			// Wrap as io.ReadCloser with GetBody=nil so net/http never retries/replays mutating calls.
			bodyReader = io.NopCloser(bytes.NewReader(encoded))
		}
	}

	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, method, targetURL, bodyReader)
	if err != nil {
		return 0, fmt.Errorf("build daemon request: %w", err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
		if !allowReplay {
			req.ContentLength = contentLen
			req.GetBody = nil
		}
	}
	setDaemonIdentityHeaders(req, sandboxID, expectedPodUID)
	for k, vals := range extraHeaders {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}

	transport := newDaemonTransport(sandboxID, trust, timeout, nil, nil)
	defer transport.CloseIdleConnections()

	httpClient := newDaemonHTTPClient(transport, timeout)

	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, classifyDaemonTransportErr(err, callCtx)
	}
	defer resp.Body.Close()

	if err := verifyDaemonResponseHeaders(resp, sandboxID, expectedPodUID); err != nil {
		return resp.StatusCode, err
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRespBytes+1))
	if err != nil {
		return resp.StatusCode, classifyDaemonTransportErr(err, callCtx)
	}
	if int64(len(raw)) > maxRespBytes {
		return resp.StatusCode, fmt.Errorf("%w: daemon response exceeded limit", ErrSandboxIdentityInvalid)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, decodeDaemonErrorResponse(resp.StatusCode, raw)
	}

	ct, ok := singleRespHeader(resp.Header, "Content-Type")
	if !ok {
		return resp.StatusCode, fmt.Errorf("%w: missing or duplicate JSON Content-Type", ErrSandboxIdentityInvalid)
	}
	mediaType, _, parseErr := mime.ParseMediaType(ct)
	if parseErr != nil || mediaType != "application/json" {
		return resp.StatusCode, fmt.Errorf("%w: expected application/json Content-Type", ErrSandboxIdentityInvalid)
	}

	if err := decodeDaemonJSONObject(raw, out); err != nil {
		return resp.StatusCode, err
	}
	return resp.StatusCode, nil
}

func isTLSIdentityError(err error) bool {
	if errors.Is(err, errPeerCertRejected) {
		return true
	}
	var unknownAuth x509.UnknownAuthorityError
	var certInvalid x509.CertificateInvalidError
	var hostErr x509.HostnameError
	var recErr tls.RecordHeaderError
	var alertErr tls.AlertError
	return errors.As(err, &unknownAuth) ||
		errors.As(err, &certInvalid) ||
		errors.As(err, &hostErr) ||
		errors.As(err, &recErr) ||
		errors.As(err, &alertErr)
}

func isValidRFC3339(v string) bool {
	if v == "" {
		return false
	}
	_, err := time.Parse(time.RFC3339, v)
	return err == nil
}
