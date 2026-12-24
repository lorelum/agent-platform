package daemonv1

import (
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	ProtocolVersion = "v1"
	ListenPort      = 4701

	HeaderProtocol  = "X-AP-Sandbox-Protocol"
	HeaderSandboxID = "X-AP-Sandbox-ID"
	HeaderPodUID    = "X-AP-Pod-UID"
	HeaderTraceID   = "X-AP-Trace-ID"

	PathReady     = "/v1/ready"
	PathStatus    = "/v1/status"
	PathIdleFence = "/v1/lifecycle/idle-fence"
	PathStop      = "/v1/lifecycle/stop"

	SPIFFEScheme   = "spiffe"
	SPIFFEHost     = "agent-platform"
	SPIFFEPrefix   = "spiffe://agent-platform/sandbox/"
	CPClientSPIFFE = SPIFFEPrefix + "control-plane"
	InstanceSuffix = ".sandbox.ap.internal"

	TLSCertFile     = "tls.crt"
	TLSKeyFile      = "tls.key"
	TLSClientCAFile = "client-ca.crt"

	MountDaemonBinDir  = "/opt/ap"
	DaemonBinaryPath   = "/opt/ap/ap-sandbox-daemon"
	MountTLSDir        = "/run/ap-tls"
	MountStateDir      = "/run/ap-daemon"
	MountWorkRoot      = "/work"
	MountWorkspacePath = "/work/workspace"
	MountInputsPath    = "/work/inputs"
	MountOutputsPath   = "/work/outputs"
	MountStagingPath   = "/work/.staging"

	EnvSandboxID          = "AP_DAEMON_SANDBOX_ID"
	EnvPodUID             = "AP_DAEMON_POD_UID"
	EnvDeadlineAt         = "AP_DAEMON_DEADLINE_AT"
	EnvIdleTimeoutSeconds = "AP_DAEMON_IDLE_TIMEOUT_SECONDS"
	EnvListenAddr         = "AP_DAEMON_LISTEN_ADDR"
	EnvTLSDir             = "AP_DAEMON_TLS_DIR"
	EnvWorkRoot           = "AP_DAEMON_WORK_ROOT"
	EnvStateDir           = "AP_DAEMON_STATE_DIR"

	LifecycleRunning         = "running"
	LifecycleIdleFenced      = "idle_fenced"
	LifecycleStopping        = "stopping"
	LifecycleDeadlineExpired = "deadline_expired"
	LifecycleUnhealthy       = "unhealthy"

	StopReasonDeletedByCaller     = "deleted_by_caller"
	StopReasonDeadlineExceeded    = "deadline_exceeded"
	StopReasonWriteFenceTimeout   = "write_fence_timeout"
	StopReasonReclaimIdleFenced   = "reclaim_idle_fenced"

	FenceReasonIdleTimeout      = "idle_timeout"
	FenceReasonDeadlineExceeded = "deadline_exceeded"
	FenceReasonExplicitStop     = "explicit_stop"
	FenceReasonDaemonUnhealthy  = "daemon_unhealthy"

	ExitCodeGracefulStop     = 0
	ExitCodeDeadlineExceeded = 124

	MinIdleTimeoutSeconds = 30
	MaxIdleTimeoutSeconds = 1800
	MinGracePeriodSeconds = 0
	MaxGracePeriodSeconds = 10
	DefaultGraceSeconds   = 2

	ErrCodeProtocolVersionUnsupported = "PROTOCOL_VERSION_UNSUPPORTED"
	ErrCodeInstanceMismatch           = "INSTANCE_MISMATCH"
	ErrCodePodUIDMismatch             = "POD_UID_MISMATCH"
	ErrCodeBusy                       = "BUSY"
	ErrCodeNotIdle                    = "NOT_IDLE"
	ErrCodeIdleFenced                 = "IDLE_FENCED"
	ErrCodeNotIdleFenced              = "NOT_IDLE_FENCED"
	ErrCodeStopping                   = "STOPPING"
	ErrCodeDeadlineExpired            = "DEADLINE_EXPIRED"
	ErrCodeDaemonUnhealthy            = "DAEMON_UNHEALTHY"
	ErrCodeLayoutNotReady             = "LAYOUT_NOT_READY"
	ErrCodeInvalidArgument            = "INVALID_ARGUMENT"
	ErrCodeMethodNotAllowed           = "METHOD_NOT_ALLOWED"
	ErrCodeNotFound                   = "NOT_FOUND"
)

// ErrorResponse is the single wire error envelope for all non-2xx daemon responses.
type ErrorResponse struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

// ActiveOp describes the single active operation currently holding the daemon slot.
type ActiveOp struct {
	Kind      string `json:"kind"`
	ID        string `json:"id"`
	StartedAt string `json:"startedAt"`
}

// ReadyResponse is returned by GET /v1/ready.
type ReadyResponse struct {
	ProtocolVersion      string    `json:"protocolVersion"`
	SandboxID            string    `json:"sandboxId"`
	PodUID               string    `json:"podUid"`
	DaemonVersion        string    `json:"daemonVersion"`
	Lifecycle            string    `json:"lifecycle"`
	DeadlineAt           string    `json:"deadlineAt"`
	IdleTimeoutSeconds   int       `json:"idleTimeoutSeconds"`
	IdleSince            string    `json:"idleSince"`
	ServerTime           string    `json:"serverTime"`
	WorkRoot             string    `json:"workRoot"`
	WorkspacePreexisting bool      `json:"workspacePreexisting"`
	ActiveOp             *ActiveOp `json:"activeOp"`
}

// StatusResponse is returned by GET /v1/status.
type StatusResponse struct {
	Lifecycle   string    `json:"lifecycle"`
	ActiveOp    *ActiveOp `json:"activeOp"`
	IdleSince   string    `json:"idleSince"`
	FencedAt    *string   `json:"fencedAt"`
	FenceReason *string   `json:"fenceReason"`
	DeadlineAt  string    `json:"deadlineAt"`
	ServerTime  string    `json:"serverTime"`
}

// IdleFenceResponse is returned by 200 OK on POST /v1/lifecycle/idle-fence.
type IdleFenceResponse struct {
	Fenced    bool   `json:"fenced"`
	Reason    string `json:"reason"`
	FencedAt  string `json:"fencedAt"`
	IdleSince string `json:"idleSince"`
}

// StopRequest is the JSON payload for POST /v1/lifecycle/stop.
type StopRequest struct {
	Reason             string `json:"reason"`
	GracePeriodSeconds *int   `json:"gracePeriodSeconds,omitempty"`
}

// StopResponse is returned by 200 OK on POST /v1/lifecycle/stop.
type StopResponse struct {
	Accepted  bool   `json:"accepted"`
	Lifecycle string `json:"lifecycle"`
	Reason    string `json:"reason"`
	StoppedAt string `json:"stoppedAt"`
}

// InstanceSPIFFE returns the exact SPIFFE URI SAN for a sandbox instance leaf.
func InstanceSPIFFE(sandboxID string) string {
	return SPIFFEPrefix + "instance/" + sandboxID
}

// InstanceSNI returns the synthetic DNS SAN / TLS ServerName for a sandbox instance.
func InstanceSNI(sandboxID string) string {
	return sandboxID + InstanceSuffix
}

// IsValidSandboxID checks lowercase 36-char UUID syntax (8-4-4-4-12 lowercase hex).
func IsValidSandboxID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return false
			}
		}
	}
	return true
}

// IsValidStopReason checks whether reason is a supported POST /v1/lifecycle/stop reason.
func IsValidStopReason(reason string) bool {
	switch reason {
	case StopReasonDeletedByCaller, StopReasonDeadlineExceeded, StopReasonWriteFenceTimeout, StopReasonReclaimIdleFenced:
		return true
	default:
		return false
	}
}

// VerifyPeerIdentity verifies non-CA status, explicit EKU, and exact single SPIFFE URI SAN.
func VerifyPeerIdentity(cert *x509.Certificate, wantSPIFFE string, wantUsage x509.ExtKeyUsage) error {
	if cert == nil {
		return errors.New("missing peer certificate")
	}
	if cert.IsCA {
		return errors.New("peer certificate must not be a CA")
	}
	if !slices.Contains(cert.ExtKeyUsage, wantUsage) {
		return fmt.Errorf("peer certificate missing required EKU %d", wantUsage)
	}
	if len(cert.URIs) != 1 || cert.URIs[0].String() != wantSPIFFE {
		return errors.New("peer certificate SPIFFE URI SAN mismatch")
	}
	return nil
}

// FormatTimestamp formats a UTC timestamp as RFC3339 (second precision).
func FormatTimestamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

// SanitizeTraceID validates an optional trace ID header value (1..64 printable ASCII without spaces).
func SanitizeTraceID(v string) bool {
	if v == "" {
		return true
	}
	if len(v) > 64 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c <= 0x20 || c >= 0x7f {
			return false
		}
	}
	return !strings.ContainsAny(v, "\r\n")
}
