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
	corev1 "k8s.io/api/core/v1"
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
	ErrSandboxPodNotRunning     = errors.New("sandbox Pod is not Running with an assigned IP")
	ErrSandboxDaemonUnreachable = errors.New("sandbox daemon unreachable")
	ErrSandboxIdentityInvalid   = errors.New("sandbox daemon response identity or version mismatch")
)

// SandboxDaemonAPIError captures a structured non-2xx error envelope from the daemon.
type SandboxDaemonAPIError struct {
	StatusCode int
	Body       daemonv1.ErrorResponse
}

func (e *SandboxDaemonAPIError) Error() string {
	return fmt.Sprintf("sandbox daemon HTTP %d (%s): %s", e.StatusCode, e.Body.Code, e.Body.Message)
}

// VerifySandboxReady re-queries K8s for the live Pod UID/IP/phase, dials over
// isolated TLS 1.3 mTLS, validates echoed identity/protocol headers, and verifies
// the returned ReadyResponse matches the frozen instance identity.
func (a *SandboxAdapter) VerifySandboxReady(ctx context.Context, sandboxID, expectedPodUID string) (daemonv1.ReadyResponse, error) {
	var resp daemonv1.ReadyResponse
	if err := a.callDaemonJSON(ctx, sandboxID, expectedPodUID, http.MethodGet, daemonv1.PathReady, nil, &resp); err != nil {
		return daemonv1.ReadyResponse{}, err
	}
	if resp.ProtocolVersion != daemonv1.ProtocolVersion ||
		resp.SandboxID != sandboxID ||
		resp.PodUID != expectedPodUID ||
		resp.Lifecycle != daemonv1.LifecycleRunning {
		return daemonv1.ReadyResponse{}, fmt.Errorf("%w: ready payload identity or lifecycle invalid", ErrSandboxIdentityInvalid)
	}
	return resp, nil
}

// GetSandboxDaemonStatus queries GET /v1/status after re-verifying K8s Pod UID and IP.
func (a *SandboxAdapter) GetSandboxDaemonStatus(ctx context.Context, sandboxID, expectedPodUID string) (daemonv1.StatusResponse, error) {
	var resp daemonv1.StatusResponse
	if err := a.callDaemonJSON(ctx, sandboxID, expectedPodUID, http.MethodGet, daemonv1.PathStatus, nil, &resp); err != nil {
		return daemonv1.StatusResponse{}, err
	}
	return resp, nil
}

// IdleFenceSandbox invokes POST /v1/lifecycle/idle-fence after re-verifying K8s Pod UID and IP.
func (a *SandboxAdapter) IdleFenceSandbox(ctx context.Context, sandboxID, expectedPodUID string) (daemonv1.IdleFenceResponse, error) {
	var resp daemonv1.IdleFenceResponse
	if err := a.callDaemonJSON(ctx, sandboxID, expectedPodUID, http.MethodPost, daemonv1.PathIdleFence, struct{}{}, &resp); err != nil {
		return daemonv1.IdleFenceResponse{}, err
	}
	return resp, nil
}

// StopSandboxDaemon invokes POST /v1/lifecycle/stop after re-verifying K8s Pod UID and IP.
func (a *SandboxAdapter) StopSandboxDaemon(ctx context.Context, sandboxID, expectedPodUID string, req daemonv1.StopRequest) (daemonv1.StopResponse, error) {
	if !daemonv1.IsValidStopReason(req.Reason) {
		return daemonv1.StopResponse{}, errors.New("invalid sandbox stop reason")
	}
	var resp daemonv1.StopResponse
	if err := a.callDaemonJSON(ctx, sandboxID, expectedPodUID, http.MethodPost, daemonv1.PathStop, req, &resp); err != nil {
		return daemonv1.StopResponse{}, err
	}
	return resp, nil
}

func (a *SandboxAdapter) callDaemonJSON(ctx context.Context, sandboxID, expectedPodUID, method, path string, reqBody any, out any) error {
	if !daemonv1.IsValidSandboxID(sandboxID) || expectedPodUID == "" {
		return errors.New("valid sandboxId and expectedPodUID are required")
	}
	a.mu.RLock()
	trust := a.trust
	a.mu.RUnlock()
	if trust == nil {
		return ErrSandboxTLSNotConfigured
	}

	// Always re-query K8s for current UID, ownership, phase, and IP before dialing.
	// Never trust a cached IP or accept a caller-supplied URL.
	obs, err := a.GetSandboxPod(ctx, sandboxID)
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
	if obs.Phase != corev1.PodRunning || obs.IP == "" {
		return fmt.Errorf("%w: phase=%s", ErrSandboxPodNotRunning, obs.Phase)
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

	callCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		callCtx, cancel = context.WithTimeout(ctx, sandboxControlRPCTimeout)
		defer cancel()
	}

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
		// Explicitly disable environment proxies and cross-instance connection reuse.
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
					return errors.New("missing verified daemon certificate chain")
				}
				return daemonv1.VerifyPeerIdentity(verifiedChains[0][0], wantSPIFFE, x509.ExtKeyUsageServerAuth)
			},
		},
	}
	defer transport.CloseIdleConnections()

	httpClient := &http.Client{
		Transport: transport,
		Timeout:   sandboxControlRPCTimeout,
		// Never follow redirects from a sandbox pod.
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("redirects from sandbox daemon are forbidden")
		},
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrSandboxDaemonUnreachable, err)
	}
	defer resp.Body.Close()

	// Verify response echoes protocol version, sandbox ID, and Pod UID identically.
	if resp.Header.Get(daemonv1.HeaderProtocol) != daemonv1.ProtocolVersion ||
		resp.Header.Get(daemonv1.HeaderSandboxID) != sandboxID ||
		resp.Header.Get(daemonv1.HeaderPodUID) != expectedPodUID {
		return fmt.Errorf("%w: response headers did not match expected instance/pod/protocol", ErrSandboxIdentityInvalid)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, sandboxControlRPCMaxBody+1))
	if err != nil {
		return fmt.Errorf("%w: read daemon response: %v", ErrSandboxDaemonUnreachable, err)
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

	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("%w: invalid JSON response: %v", ErrSandboxIdentityInvalid, err)
		}
	}
	return nil
}
