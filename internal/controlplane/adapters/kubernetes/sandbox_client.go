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
	"net"
	"net/http"
	"strconv"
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
	ErrSandboxIdentityInvalid   = errors.New("sandbox daemon response identity, protocol, or payload invalid")

	errPeerCertRejected = errors.New("peer certificate identity mismatch")
)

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

func (a *SandboxAdapter) callDaemonJSON(ctx context.Context, sandboxID, expectedPodUID string, useCleanupBudget bool, method, path string, reqBody any, out any) error {
	if !daemonv1.IsValidSandboxID(sandboxID) || expectedPodUID == "" {
		return errors.New("valid sandboxId and expectedPodUID are required")
	}
	a.mu.RLock()
	trust := a.trust
	a.mu.RUnlock()
	if trust == nil {
		return ErrSandboxTLSNotConfigured
	}

	// Re-query K8s before dialing (provision budget for Ready/Status, cleanup budget
	// for IdleFence/Stop); refuse deleting or terminated Pods even if Phase is Running.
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
		return err
	}
	if !obs.Exists {
		return ErrSandboxPodNotFound
	}
	if !obs.Owned {
		return ErrSandboxOwnershipMismatch
	}
	if obs.UID != expectedPodUID {
		return ErrSandboxPodUIDMismatch
	}
	if obs.Deleting || obs.ContainerTerminated || obs.Phase != PodPhaseRunning || obs.IP == "" {
		return fmt.Errorf("%w: phase=%s deleting=%v terminated=%v", ErrSandboxPodNotRunning, obs.Phase, obs.Deleting, obs.ContainerTerminated)
	}
	if net.ParseIP(obs.IP) == nil {
		return fmt.Errorf("%w: invalid K8s Pod IP", ErrSandboxPodNotRunning)
	}

	port := daemonv1.ListenPort
	if a.daemonPortOverride > 0 {
		port = a.daemonPortOverride
	}
	targetURL := "https://" + net.JoinHostPort(obs.IP, strconv.Itoa(port)) + path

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
	req.Header.Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
	req.Header.Set(daemonv1.HeaderSandboxID, sandboxID)
	req.Header.Set(daemonv1.HeaderPodUID, expectedPodUID)

	wantSPIFFE := daemonv1.InstanceSPIFFE(sandboxID)
	transport := &http.Transport{
		Proxy:                 nil,
		DisableKeepAlives:     true,
		ForceAttemptHTTP2:     false,
		TLSHandshakeTimeout:   sandboxDialTimeout,
		ResponseHeaderTimeout: sandboxControlRPCTimeout,
		DialContext: (&net.Dialer{
			Timeout: sandboxDialTimeout,
		}).DialContext,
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
				return nil
			},
		},
	}
	defer transport.CloseIdleConnections()

	httpClient := &http.Client{
		Transport: transport,
		Timeout:   sandboxControlRPCTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("redirects from sandbox daemon are forbidden")
		},
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		// Distinguish TLS/identity failures from transient reachability without leaking Pod IP.
		if isTLSIdentityError(err) {
			return ErrSandboxTLSIdentity
		}
		return ErrSandboxDaemonUnreachable
	}
	defer resp.Body.Close()

	if resp.Header.Get(daemonv1.HeaderProtocol) != daemonv1.ProtocolVersion ||
		resp.Header.Get(daemonv1.HeaderSandboxID) != sandboxID ||
		resp.Header.Get(daemonv1.HeaderPodUID) != expectedPodUID {
		return fmt.Errorf("%w: response headers did not match expected instance/pod/protocol", ErrSandboxIdentityInvalid)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, sandboxControlRPCMaxBody+1))
	if err != nil {
		return ErrSandboxDaemonUnreachable
	}
	if len(raw) > sandboxControlRPCMaxBody {
		return fmt.Errorf("%w: daemon response exceeded limit", ErrSandboxIdentityInvalid)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiErr daemonv1.ErrorResponse
		if err := json.Unmarshal(raw, &apiErr); err != nil || apiErr.Code == "" {
			return &SandboxDaemonAPIError{
				StatusCode: resp.StatusCode,
				Body: daemonv1.ErrorResponse{
					Code:    "INVALID_RESPONSE",
					Message: "non-JSON error response from sandbox daemon",
				},
			}
		}
		return &SandboxDaemonAPIError{StatusCode: resp.StatusCode, Body: apiErr}
	}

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
