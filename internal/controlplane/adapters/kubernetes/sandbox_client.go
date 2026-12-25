package k8s

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

const (
	sandboxControlRPCMaxBody = 64 << 10
	sandboxControlRPCTimeout = 5 * time.Second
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

// SandboxReadyExpectation freezes the exact A2 readiness contract parameters CP
// must verify before marking a Sandbox ready.
type SandboxReadyExpectation struct {
	SandboxID          string
	PodUID             string
	DeadlineAt         time.Time
	IdleTimeoutSeconds int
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
	idleArmed := &atomic.Bool{}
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
			idleArmed:     idleArmed,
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

	gBody := newGuardedUploadBody(req.Body, func() {
		idleArmed.Store(true)
		connMu.Lock()
		ic := activeConn
		connMu.Unlock()
		if ic != nil && handshakeDone.Load() {
			_ = ic.Conn.SetReadDeadline(ic.nextIdleDeadline())
		}
	})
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
	onEOF     func()
	eofOnce   sync.Once
	aborted   atomic.Bool
	closed    atomic.Bool
	closeOnce sync.Once
	closedCh  chan struct{}
}

func newGuardedUploadBody(r io.Reader, onEOF func()) *guardedUploadBody {
	return &guardedUploadBody{
		r:        r,
		onEOF:    onEOF,
		closedCh: make(chan struct{}),
	}
}

func (g *guardedUploadBody) Read(p []byte) (int, error) {
	if g.aborted.Load() {
		return 0, io.ErrClosedPipe
	}
	n, err := g.r.Read(p)
	if errors.Is(err, io.EOF) {
		g.eofOnce.Do(func() {
			if g.onEOF != nil {
				g.onEOF()
			}
		})
	}
	return n, err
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
		<-g.closedCh
		return
	}
	// If r does not support AbortRead (e.g. an in-memory test pipe), wait briefly
	// for transport writeLoop to notice cancellation and invoke Close.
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
		if c.idleArmed != nil && !c.idleArmed.Load() {
			// Before upload body EOF (upload) or before 200 response headers (export preflight),
			// bound waiting reads by the total request budget, NOT the 30s streaming idle timeout.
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

func (a *SandboxAdapter) callDaemonJSON(ctx context.Context, sandboxID, expectedPodUID string, useCleanupBudget bool, method, path string, reqBody any, out any) error {
	targetURL, trust, err := a.prepareDaemonDial(ctx, sandboxID, expectedPodUID, useCleanupBudget, path)
	if err != nil {
		return err
	}

	var bodyReader io.Reader
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal daemon request: %w", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}

	callCtx, cancel := context.WithTimeout(ctx, sandboxControlRPCTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, method, targetURL, bodyReader)
	if err != nil {
		return fmt.Errorf("build daemon request: %w", err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	setDaemonIdentityHeaders(req, sandboxID, expectedPodUID)

	transport := newDaemonTransport(sandboxID, trust, sandboxControlRPCTimeout, nil, nil)
	defer transport.CloseIdleConnections()

	httpClient := newDaemonHTTPClient(transport, sandboxControlRPCTimeout)

	resp, err := httpClient.Do(req)
	if err != nil {
		// Distinguish TLS/identity failures from transient reachability without leaking Pod IP.
		if isTLSIdentityError(err) {
			return ErrSandboxTLSIdentity
		}
		return ErrSandboxDaemonUnreachable
	}
	defer resp.Body.Close()

	if err := verifyDaemonResponseHeaders(resp, sandboxID, expectedPodUID); err != nil {
		return err
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, sandboxControlRPCMaxBody+1))
	if err != nil {
		return ErrSandboxDaemonUnreachable
	}
	if len(raw) > sandboxControlRPCMaxBody {
		return fmt.Errorf("%w: daemon response exceeded limit", ErrSandboxIdentityInvalid)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return decodeDaemonErrorResponse(resp.StatusCode, raw)
	}

	return decodeDaemonJSONObject(raw, out)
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
