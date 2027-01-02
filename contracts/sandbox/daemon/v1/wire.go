package daemonv1

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	ProtocolVersion = "v1"
	ListenPort      = 4701

	HeaderProtocol       = "X-AP-Sandbox-Protocol"
	HeaderSandboxID      = "X-AP-Sandbox-ID"
	HeaderPodUID         = "X-AP-Pod-UID"
	HeaderTraceID        = "X-AP-Trace-ID"
	HeaderUploadMode     = "X-AP-Upload-Mode"
	HeaderUploadTarget   = "X-AP-Upload-Target"
	HeaderContentSHA256  = "X-AP-Content-SHA256"
	HeaderUploadDeadline = "X-AP-Upload-Deadline"
	HeaderExportFormat   = "X-AP-Export-Format"
	HeaderSource         = "X-AP-Source"
	HeaderStream         = "X-AP-Stream"
	HeaderOffset         = "X-AP-Offset"
	HeaderNextOffset     = "X-AP-Next-Offset"
	HeaderTotalBytes     = "X-AP-Total-Bytes"
	HeaderEmittedBytes   = "X-AP-Emitted-Bytes"
	HeaderTruncated      = "X-AP-Truncated"
	HeaderEOF            = "X-AP-EOF"
	HeaderSliceSHA256    = "X-AP-Slice-SHA256"
	HeaderGatewayToken   = "X-AP-Gateway-Token"
	HeaderGatewayURL     = "X-AP-Gateway-URL"

	NetworkNone            = "none"
	NetworkGatewayOnly     = "gateway-only"
	NetworkInternet        = "internet"
	NetworkInternetGateway = "internet-gateway"

	GatewayExecHostname = "gateway-exec.example.internal"
	GatewayExecPort     = 8082
	GatewayExecURL      = "http://gateway-exec.example.internal:8082"

	EnvChildGatewayURL   = "AP_GATEWAY_URL"
	EnvChildGatewayToken = "AP_GATEWAY_TOKEN"

	PathReady         = "/v1/ready"
	PathStatus        = "/v1/status"
	PathIdleFence     = "/v1/lifecycle/idle-fence"
	PathStop          = "/v1/lifecycle/stop"
	PathUploadsPrefix = "/v1/uploads/"
	PathExports       = "/v1/exports"
	PathFiles         = "/v1/files"
	PathExecs         = "/v1/execs"
	PathExecsPrefix   = "/v1/execs/"

	SourceSandbox          = "sandbox"
	UploadModeDirectory    = "directory"
	UploadModeFile         = "file"
	ContentTypeGzip        = "application/gzip"
	ContentTypeOctetStream = "application/octet-stream"
	ExportFormatTarGzip    = "tar+gzip"
	ExportHeaderFormatV1   = "multipart-tar-gzip-v1"
	ExportManifestVersion  = "v1"

	ActiveOpKindUpload = "upload"
	ActiveOpKindExport = "export"
	ActiveOpKindExec   = "exec"

	UploadStatusReceiving = "receiving"
	UploadStatusCommitted = "committed"
	UploadStatusFailed    = "failed"

	ExecStatusStarting   = "starting"
	ExecStatusRunning    = "running"
	ExecStatusSucceeded  = "succeeded"
	ExecStatusFailed     = "failed"
	ExecStatusTimedOut   = "timed_out"
	ExecStatusCancelled  = "cancelled"
	ExecStatusNotStarted = "not_started"

	TerminatedByCallerKill      = "caller_kill"
	TerminatedByExecTimeout     = "exec_timeout"
	TerminatedBySandboxDeadline = "sandbox_deadline"
	TerminatedBySandboxStop     = "sandbox_stop"

	LogStreamStdout = "stdout"
	LogStreamStderr = "stderr"

	DefaultSystemPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	DefaultBasePath   = DefaultSystemPath + ":/work/bin:/work/tools/bin"
	DefaultBaseHome   = "/home/sandbox"
	DefaultBaseTmpDir = "/tmp"
	DefaultBaseLang   = "C.UTF-8"

	EmptyBytesSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

	ExportEntryKindDirectory = "directory"
	ExportEntryKindFile      = "file"
	ExportEntryKindSymlink   = "symlink"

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
	EnvTemplateEnvB64     = "AP_DAEMON_TEMPLATE_ENV_B64"
	EnvNetwork            = "AP_DAEMON_NETWORK"

	LifecycleRunning         = "running"
	LifecycleIdleFenced      = "idle_fenced"
	LifecycleStopping        = "stopping"
	LifecycleDeadlineExpired = "deadline_expired"
	LifecycleUnhealthy       = "unhealthy"

	StopReasonDeletedByCaller   = "deleted_by_caller"
	StopReasonDeadlineExceeded  = "deadline_exceeded"
	StopReasonWriteFenceTimeout = "write_fence_timeout"
	StopReasonReclaimIdleFenced = "reclaim_idle_fenced"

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

	UploadDirCompressedMaxBytes   int64 = 128 << 20
	UploadDirUncompressedMaxBytes int64 = 512 << 20
	UploadFileMaxBytes            int64 = 128 << 20
	UploadMaxEntries                    = 20000
	UploadMaxPathBytes                  = 1024
	UploadMaxDepth                      = 64
	UploadDirTimeoutSeconds             = 300
	UploadFileTimeoutSeconds            = 120
	UploadIdleTimeoutSeconds            = 30

	ExportMaxPaths             = 64
	ExportMaxExcludes          = 32
	ExportMaxRequestBodyBytes  = int64(16 << 10)
	ExportTimeoutSeconds       = 300
	ExportIdleTimeoutSeconds   = 30
	ExportUncompressedMaxBytes = int64(512 << 20)
	ExportCompressedMaxBytes   = int64(256 << 20)
	ExportMaxFileBytes         = int64(128 << 20)
	ExportMaxEntries           = 20000

	ExecMaxRequestBodyBytes         int64 = 2 << 20
	ExecInternalMaxRequestBodyBytes int64 = (2 << 20) + (4 << 10)
	ExecMaxArgvCount                      = 256
	ExecMaxArgvBytes                      = 64 << 10
	ExecMaxEnvCount                       = 64
	ExecMaxEnvBytes                       = 32 << 10
	ExecMaxStdinBytes               int64 = 1 << 20
	ExecDefaultTimeoutSeconds             = 300
	ExecMinTimeoutSeconds                 = 1
	LegacyExecMaxTimeoutSeconds           = 3600
	ExecMaxTimeoutSeconds                 = 25200
	ExecMaxWaitMs                         = 30000
	ExecMaxPerSandbox                     = 256
	ExecSubmitTimeoutSeconds              = 10
	ExecReapTimeoutSeconds                = 5
	LogTotalRetainedMaxBytes        int64 = 192 << 20
	LogStreamRetainedMaxBytes       int64 = 16 << 20
	LogDefaultSliceBytes            int64 = 1 << 20
	LogMaxSliceBytes                int64 = 4 << 20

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
	ErrCodeUploadNotFound             = "UPLOAD_NOT_FOUND"
	ErrCodeUploadFenced               = "UPLOAD_FENCED"
	ErrCodeUploadConflict             = "UPLOAD_CONFLICT"
	ErrCodeUploadInProgress           = "UPLOAD_IN_PROGRESS"
	ErrCodeUploadTargetExists         = "UPLOAD_TARGET_EXISTS"
	ErrCodeUploadDeadlineExceeded     = "UPLOAD_DEADLINE_EXCEEDED"
	ErrCodeDigestMismatch             = "DIGEST_MISMATCH"
	ErrCodeArchiveInvalid             = "ARCHIVE_INVALID"
	ErrCodePayloadTooLarge            = "PAYLOAD_TOO_LARGE"
	ErrCodeUnsupportedMediaType       = "UNSUPPORTED_MEDIA_TYPE"
	ErrCodePathNotFound               = "PATH_NOT_FOUND"
	ErrCodeSymlinkEscapesRoot         = "SYMLINK_ESCAPES_ROOT"
	ErrCodeUnsupportedFileType        = "UNSUPPORTED_FILE_TYPE"
	ErrCodeExecNotFound               = "EXEC_NOT_FOUND"
	ErrCodeExecFenced                 = "EXEC_FENCED"
	ErrCodeExecConflict               = "EXEC_CONFLICT"
	ErrCodeExecLimitReached           = "EXEC_LIMIT_REACHED"
	ErrCodeExecCwdMissing             = "EXEC_CWD_MISSING"
	ErrCodeExecSpawnFailed            = "EXEC_SPAWN_FAILED"
	ErrCodeReapFailed                 = "REAP_FAILED"
	ErrCodeInjectGatewayDisallowed    = "INJECT_GATEWAY_DISALLOWED"
	ErrCodeLogOffsetOutOfRange        = "LOG_OFFSET_OUT_OF_RANGE"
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

// ExecTimeoutLimit reserves zero for an omitted legacy Ready field.
type ExecTimeoutLimit int

func (v *ExecTimeoutLimit) UnmarshalJSON(data []byte) error {
	var n int
	if err := json.Unmarshal(data, &n); err != nil {
		return err
	}
	if n < LegacyExecMaxTimeoutSeconds || n > ExecMaxTimeoutSeconds {
		return errors.New("invalid execMaxTimeoutSeconds")
	}
	*v = ExecTimeoutLimit(n)
	return nil
}

// ReadyResponse is returned by GET /v1/ready.
type ReadyResponse struct {
	ExecMaxTimeoutSeconds     ExecTimeoutLimit `json:"execMaxTimeoutSeconds,omitempty"`
	ProtocolVersion           string           `json:"protocolVersion"`
	SandboxID                 string           `json:"sandboxId"`
	PodUID                    string           `json:"podUid"`
	DaemonVersion             string           `json:"daemonVersion"`
	Lifecycle                 string           `json:"lifecycle"`
	DeadlineAt                string           `json:"deadlineAt"`
	IdleTimeoutSeconds        int              `json:"idleTimeoutSeconds"`
	IdleSince                 string           `json:"idleSince"`
	ServerTime                string           `json:"serverTime"`
	WorkRoot                  string           `json:"workRoot"`
	WorkspacePreexisting      bool             `json:"workspacePreexisting"`
	ActiveOp                  *ActiveOp        `json:"activeOp"`
	Network                   string           `json:"network,omitempty"`
	GatewayInjectionSupported bool             `json:"gatewayInjectionSupported"`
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

// UploadState is the wire upload state returned by POST/GET /v1/uploads/{uploadKey}
// and embedded in UploadFenceAbsentResponse when existed=true.
type UploadState struct {
	UploadKey         string  `json:"uploadKey"`
	Mode              string  `json:"mode"`
	Target            string  `json:"target"`
	ContentSHA256     string  `json:"contentSha256"`
	Status            string  `json:"status"`
	Source            string  `json:"source"`
	CompressedBytes   int64   `json:"compressedBytes"`
	UncompressedBytes int64   `json:"uncompressedBytes"`
	EntryCount        int     `json:"entryCount"`
	CommittedAt       *string `json:"committedAt"`
	ErrorCode         *string `json:"errorCode"`
}

// UploadFenceAbsentResponse is returned by POST /v1/uploads/{uploadKey}/fence-absent.
type UploadFenceAbsentResponse struct {
	Existed bool         `json:"existed"`
	Fenced  bool         `json:"fenced"`
	Upload  *UploadState `json:"upload"`
}

// ExportRequest is the JSON payload for POST /v1/exports.
type ExportRequest struct {
	Paths   []string `json:"paths"`
	Exclude []string `json:"exclude,omitempty"`
	Format  string   `json:"format,omitempty"`
}

// ExportManifestEntry describes a single exported directory, regular file, or symlink.
type ExportManifestEntry struct {
	Path       string  `json:"path"`
	Kind       string  `json:"kind"`
	Size       int64   `json:"size"`
	Mode       string  `json:"mode"`
	SHA256     *string `json:"sha256,omitempty"`
	LinkTarget *string `json:"linkTarget,omitempty"`
}

// ExportManifest is the Part 2 completion manifest emitted by POST /v1/exports.
type ExportManifest struct {
	ManifestVersion   string                `json:"manifestVersion"`
	Complete          bool                  `json:"complete"`
	Source            string                `json:"source"`
	SandboxID         string                `json:"sandboxId"`
	PodUID            string                `json:"podUid"`
	ExportedAt        string                `json:"exportedAt"`
	ArchiveSHA256     string                `json:"archiveSha256"`
	ArchiveBytes      int64                 `json:"archiveBytes"`
	UncompressedBytes int64                 `json:"uncompressedBytes"`
	EntryCount        int                   `json:"entryCount"`
	Entries           []ExportManifestEntry `json:"entries"`
}

// UploadPath returns the daemon path for POST/GET /v1/uploads/{uploadKey}.
func UploadPath(uploadKey string) string {
	return PathUploadsPrefix + uploadKey
}

// UploadFenceAbsentPath returns the daemon path for POST /v1/uploads/{uploadKey}/fence-absent.
func UploadFenceAbsentPath(uploadKey string) string {
	return PathUploadsPrefix + uploadKey + "/fence-absent"
}

// ExecRequest is the internal JSON payload for POST /v1/execs.
type ExecRequest struct {
	ExecID              string            `json:"execId"`
	OpKey               string            `json:"opKey"`
	RequestFingerprint  string            `json:"requestFingerprint"`
	Argv                []string          `json:"argv"`
	Cwd                 string            `json:"cwd"`
	Env                 map[string]string `json:"env,omitempty"`
	StdinBase64         string            `json:"stdinBase64,omitempty"`
	EffectiveDeadlineAt string            `json:"effectiveDeadlineAt"`
	InjectGateway       bool              `json:"injectGateway"`
}

// ExecState is the wire state returned by POST /v1/execs, GET /v1/execs/{execId},
// POST /v1/execs/{execId}/kill, and embedded in ExecFenceAbsentResponse when existed=true.
type ExecState struct {
	ExecID              string  `json:"execId"`
	OpKey               string  `json:"opKey"`
	RequestFingerprint  string  `json:"requestFingerprint"`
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
	StartedAt           *string `json:"startedAt"`
	FinishedAt          *string `json:"finishedAt"`
	ErrorCode           *string `json:"errorCode"`
}

// ExecListResponse is returned by internal GET /v1/execs (at most 256 metadata items).
type ExecListResponse struct {
	Items []ExecState `json:"items"`
}

// ExecFenceAbsentResponse is returned by POST /v1/execs/{execId}/fence-absent.
type ExecFenceAbsentResponse struct {
	Existed bool       `json:"existed"`
	Fenced  bool       `json:"fenced"`
	Exec    *ExecState `json:"exec"`
}

// ExecKillRequest is the optional JSON payload for POST /v1/execs/{execId}/kill.
type ExecKillRequest struct {
	GracePeriodSeconds *int `json:"gracePeriodSeconds,omitempty"`
}

// ExecPath returns the daemon path for GET /v1/execs/{execId}.
func ExecPath(execID string) string {
	return PathExecsPrefix + execID
}

// ExecFenceAbsentPath returns the daemon path for POST /v1/execs/{execId}/fence-absent.
func ExecFenceAbsentPath(execID string) string {
	return PathExecsPrefix + execID + "/fence-absent"
}

// ExecKillPath returns the daemon path for POST /v1/execs/{execId}/kill.
func ExecKillPath(execID string) string {
	return PathExecsPrefix + execID + "/kill"
}

// ExecLogsPath returns the daemon path for GET /v1/execs/{execId}/logs.
func ExecLogsPath(execID string) string {
	return PathExecsPrefix + execID + "/logs"
}

// IsValidExecID checks lowercase 36-char UUID syntax (same grammar as sandboxId).
func IsValidExecID(id string) bool { return IsValidSandboxID(id) }

// IsValidRequestFingerprint validates "sha256:" + 64-char lowercase hex.
func IsValidRequestFingerprint(fp string) bool {
	if !strings.HasPrefix(fp, "sha256:") {
		return false
	}
	return IsValidSHA256Hex(strings.TrimPrefix(fp, "sha256:"))
}

// IsValidDaemonExecStatus reports whether s is a valid daemon-emitted ExecStatus.
func IsValidDaemonExecStatus(s string) bool {
	switch s {
	case ExecStatusStarting, ExecStatusRunning, ExecStatusSucceeded,
		ExecStatusFailed, ExecStatusTimedOut, ExecStatusCancelled, ExecStatusNotStarted:
		return true
	default:
		return false
	}
}

// IsTerminalDaemonExecStatus reports whether s is a terminal daemon ExecStatus.
func IsTerminalDaemonExecStatus(s string) bool {
	switch s {
	case ExecStatusSucceeded, ExecStatusFailed, ExecStatusTimedOut, ExecStatusCancelled, ExecStatusNotStarted:
		return true
	default:
		return false
	}
}

// IsValidTerminatedBy reports whether v is a valid terminatedBy enum value.
func IsValidTerminatedBy(v string) bool {
	switch v {
	case TerminatedByCallerKill, TerminatedByExecTimeout, TerminatedBySandboxDeadline, TerminatedBySandboxStop:
		return true
	default:
		return false
	}
}

// IsValidLogStream reports whether s is "stdout" or "stderr".
func IsValidLogStream(s string) bool {
	return s == LogStreamStdout || s == LogStreamStderr
}

// IsValidNetwork reports whether n is a supported Sandbox network mode.
func IsValidNetwork(n string) bool {
	switch n {
	case NetworkNone, NetworkGatewayOnly, NetworkInternet, NetworkInternetGateway:
		return true
	default:
		return false
	}
}

// NetworkRequiresInternet reports whether n grants controlled public internet egress.
func NetworkRequiresInternet(n string) bool {
	return n == NetworkInternet || n == NetworkInternetGateway
}

// NetworkRequiresGateway reports whether n grants AP execution-plane model gateway access.
func NetworkRequiresGateway(n string) bool {
	return n == NetworkGatewayOnly || n == NetworkInternetGateway
}

// ValidateGatewayExecCredentials validates per-exec mTLS gateway injection headers
// without ever echoing the token value in returned errors.
func ValidateGatewayExecCredentials(rawURL, token string) error {
	if rawURL != GatewayExecURL {
		return errors.New("invalid gateway URL")
	}
	if token == "" || len(token) > 4096 || !utf8.ValidString(token) || strings.TrimSpace(token) != token || strings.ContainsAny(token, " \t\r\n\x00") {
		return errors.New("invalid gateway token")
	}
	return nil
}

// IsReservedEnvKey reports whether k is a platform-reserved environment variable name
// (HOME, TMPDIR, or any AP_* case-insensitively).
func IsReservedEnvKey(k string) bool {
	upper := strings.ToUpper(k)
	return strings.HasPrefix(upper, "AP_") || upper == "HOME" || upper == "TMPDIR"
}

// ValidateExecEnv validates an environment map against A5 limits and reserved keys.
func ValidateExecEnv(env map[string]string) error {
	if len(env) > ExecMaxEnvCount {
		return errors.New("env exceeds maximum of 64 entries")
	}
	totalBytes := 0
	for k, v := range env {
		if k == "" || !utf8.ValidString(k) || strings.ContainsAny(k, "=\x00\r\n") {
			return errors.New("invalid env key")
		}
		if IsReservedEnvKey(k) {
			return fmt.Errorf("env key %q is reserved", k)
		}
		if !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
			return errors.New("invalid env value")
		}
		totalBytes += len(k) + len(v)
		if totalBytes > ExecMaxEnvBytes {
			return errors.New("env exceeds maximum of 32 KiB")
		}
	}
	return nil
}

// EncodeTemplateEnvB64 validates and encodes frozen template default env as Base64 JSON
// for passing via AP_DAEMON_TEMPLATE_ENV_B64 without Kubernetes $(...) expansion.
func EncodeTemplateEnvB64(env map[string]string) (string, error) {
	if err := ValidateExecEnv(env); err != nil {
		return "", err
	}
	if env == nil {
		env = map[string]string{}
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return "", fmt.Errorf("marshal template env: %w", err)
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

// DecodeTemplateEnvB64 decodes and strictly validates AP_DAEMON_TEMPLATE_ENV_B64.
func DecodeTemplateEnvB64(encoded string) (map[string]string, error) {
	if encoded == "" {
		return map[string]string{}, nil
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return nil, errors.New("invalid base64 template env")
	}
	if !utf8.Valid(raw) {
		return nil, errors.New("template env JSON must be valid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	env, err := decodeStrictJSONStringMap(dec, ExecMaxEnvCount)
	if err != nil {
		return nil, fmt.Errorf("invalid template env JSON: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing tokens in template env")
	}
	if err := ValidateExecEnv(env); err != nil {
		return nil, err
	}
	return env, nil
}

// ValidateExecArgv validates argv count, UTF-8/NUL safety, and 64 KiB total size.
func ValidateExecArgv(argv []string) error {
	if len(argv) < 1 || len(argv) > ExecMaxArgvCount {
		return errors.New("argv must contain between 1 and 256 entries")
	}
	if argv[0] == "" {
		return errors.New("argv[0] must be non-empty")
	}
	totalBytes := 0
	for _, arg := range argv {
		if !utf8.ValidString(arg) || strings.ContainsRune(arg, 0) {
			return errors.New("argv contains invalid UTF-8 or NUL")
		}
		totalBytes += len(arg)
		if totalBytes > ExecMaxArgvBytes {
			return errors.New("argv exceeds maximum of 64 KiB")
		}
	}
	return nil
}

// NormalizeExecCwd validates and canonicalizes an exec working directory under /work
// (stripping a single trailing slash, forbidding //, ., .., NUL, \, /work/.staging).
func NormalizeExecCwd(raw string) (string, error) {
	if raw == "" || !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) || strings.ContainsRune(raw, '\\') {
		return "", errors.New("invalid cwd")
	}
	if !strings.HasPrefix(raw, "/") {
		return "", errors.New("cwd must be an absolute path")
	}
	if strings.Contains(raw, "//") {
		return "", errors.New("cwd must not contain empty path segments")
	}
	cwd := raw
	if len(cwd) > 1 && strings.HasSuffix(cwd, "/") {
		cwd = strings.TrimSuffix(cwd, "/")
	}
	if len(cwd) > UploadMaxPathBytes {
		return "", errors.New("cwd exceeds maximum path length")
	}
	segs := strings.Split(cwd[1:], "/")
	if len(segs) > UploadMaxDepth {
		return "", errors.New("cwd exceeds maximum depth")
	}
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return "", errors.New("cwd contains invalid segment")
		}
	}
	if segs[0] != "work" {
		return "", errors.New("cwd must be within /work")
	}
	if len(segs) >= 2 && segs[1] == ".staging" {
		return "", errors.New("cwd must not point to /work/.staging")
	}
	return cwd, nil
}

// DecodeExecStdinBase64 strictly decodes standard Base64 stdin (max 1 MiB decoded)
// and returns the decoded bytes alongside their lowercase 64-hex SHA-256 digest.
func DecodeExecStdinBase64(b64 string) ([]byte, string, error) {
	if b64 == "" {
		return nil, EmptyBytesSHA256, nil
	}
	if !utf8.ValidString(b64) || strings.ContainsAny(b64, " \t\r\n") {
		return nil, "", errors.New("stdinBase64 must be canonical standard base64 without whitespace")
	}
	// Quick pre-check before allocating decode buffer.
	if int64(base64.StdEncoding.DecodedLen(len(b64))) > ExecMaxStdinBytes+2 {
		return nil, "", errors.New("stdinBase64 exceeds maximum decoded size of 1 MiB")
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(b64)
	if err != nil {
		return nil, "", errors.New("invalid stdinBase64")
	}
	if int64(len(decoded)) > ExecMaxStdinBytes {
		return nil, "", errors.New("stdinBase64 exceeds maximum decoded size of 1 MiB")
	}
	sum := sha256.Sum256(decoded)
	return decoded, hex.EncodeToString(sum[:]), nil
}

// ParseStrictDaemonExecRequest strictly parses a daemon POST /v1/execs JSON payload.
func ParseStrictDaemonExecRequest(raw []byte) (ExecRequest, []byte, error) {
	if len(bytes.TrimSpace(raw)) == 0 || !utf8.Valid(raw) {
		return ExecRequest{}, nil, errors.New("exec request body must be valid UTF-8 JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return ExecRequest{}, nil, errors.New("exec request must be a JSON object")
	}
	var req ExecRequest
	seen := make(map[string]struct{}, 9)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return ExecRequest{}, nil, errors.New("invalid exec JSON")
		}
		key, ok := keyTok.(string)
		if !ok {
			return ExecRequest{}, nil, errors.New("expected string JSON key")
		}
		if _, dup := seen[key]; dup {
			return ExecRequest{}, nil, errors.New("duplicate exec JSON key")
		}
		seen[key] = struct{}{}
		switch key {
		case "execId":
			v, err := decodeStrictJSONString(dec)
			if err != nil {
				return ExecRequest{}, nil, errors.New("execId must be a string")
			}
			req.ExecID = v
		case "opKey":
			v, err := decodeStrictJSONString(dec)
			if err != nil {
				return ExecRequest{}, nil, errors.New("opKey must be a string")
			}
			req.OpKey = v
		case "requestFingerprint":
			v, err := decodeStrictJSONString(dec)
			if err != nil {
				return ExecRequest{}, nil, errors.New("requestFingerprint must be a string")
			}
			req.RequestFingerprint = v
		case "argv":
			v, err := decodeStrictJSONStringArray(dec, ExecMaxArgvCount)
			if err != nil {
				return ExecRequest{}, nil, err
			}
			req.Argv = v
		case "cwd":
			v, err := decodeStrictJSONString(dec)
			if err != nil {
				return ExecRequest{}, nil, errors.New("cwd must be a string")
			}
			req.Cwd = v
		case "env":
			v, err := decodeStrictJSONStringMap(dec, ExecMaxEnvCount)
			if err != nil {
				return ExecRequest{}, nil, err
			}
			req.Env = v
		case "stdinBase64":
			v, err := decodeStrictJSONString(dec)
			if err != nil {
				return ExecRequest{}, nil, errors.New("stdinBase64 must be a string")
			}
			req.StdinBase64 = v
		case "effectiveDeadlineAt":
			v, err := decodeStrictJSONString(dec)
			if err != nil {
				return ExecRequest{}, nil, errors.New("effectiveDeadlineAt must be a string")
			}
			req.EffectiveDeadlineAt = v
		case "injectGateway":
			v, err := decodeStrictJSONBool(dec)
			if err != nil {
				return ExecRequest{}, nil, errors.New("injectGateway must be a boolean")
			}
			req.InjectGateway = v
		default:
			return ExecRequest{}, nil, errors.New("unknown exec JSON field")
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return ExecRequest{}, nil, errors.New("malformed exec JSON object")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return ExecRequest{}, nil, errors.New("unexpected trailing tokens")
	}
	if !IsValidExecID(req.ExecID) {
		return ExecRequest{}, nil, errors.New("invalid execId")
	}
	if !IsValidKey(req.OpKey) {
		return ExecRequest{}, nil, errors.New("invalid opKey")
	}
	if !IsValidRequestFingerprint(req.RequestFingerprint) {
		return ExecRequest{}, nil, errors.New("invalid requestFingerprint")
	}
	if err := ValidateExecArgv(req.Argv); err != nil {
		return ExecRequest{}, nil, err
	}
	normCwd, err := NormalizeExecCwd(req.Cwd)
	if err != nil {
		return ExecRequest{}, nil, err
	}
	req.Cwd = normCwd
	if err := ValidateExecEnv(req.Env); err != nil {
		return ExecRequest{}, nil, err
	}
	if _, err := time.Parse(time.RFC3339Nano, req.EffectiveDeadlineAt); err != nil {
		return ExecRequest{}, nil, errors.New("invalid effectiveDeadlineAt")
	}
	stdinBytes, _, err := DecodeExecStdinBase64(req.StdinBase64)
	if err != nil {
		return ExecRequest{}, nil, err
	}
	return req, stdinBytes, nil
}

// ParseStrictExecKillRequest strictly parses an optional POST .../kill JSON body
// (empty body defaults gracePeriodSeconds to DefaultGraceSeconds = 2).
func ParseStrictExecKillRequest(raw []byte) (int, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return DefaultGraceSeconds, nil
	}
	if !utf8.Valid(raw) {
		return 0, errors.New("kill request body must be valid UTF-8 JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return 0, errors.New("kill request must be a JSON object")
	}
	grace := DefaultGraceSeconds
	seen := make(map[string]struct{}, 1)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return 0, errors.New("invalid kill JSON")
		}
		key, ok := keyTok.(string)
		if !ok {
			return 0, errors.New("expected string JSON key")
		}
		if _, dup := seen[key]; dup {
			return 0, errors.New("duplicate kill JSON key")
		}
		seen[key] = struct{}{}
		switch key {
		case "gracePeriodSeconds":
			v, err := decodeStrictJSONInt(dec)
			if err != nil {
				return 0, errors.New("gracePeriodSeconds must be an integer")
			}
			if v < MinGracePeriodSeconds || v > MaxGracePeriodSeconds {
				return 0, errors.New("gracePeriodSeconds out of range")
			}
			grace = v
		default:
			return 0, errors.New("unknown kill JSON field")
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return 0, errors.New("malformed kill JSON object")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return 0, errors.New("unexpected trailing tokens")
	}
	return grace, nil
}

func decodeStrictJSONString(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	s, ok := tok.(string)
	if !ok {
		return "", errors.New("expected string")
	}
	return s, nil
}

func decodeStrictJSONBool(dec *json.Decoder) (bool, error) {
	tok, err := dec.Token()
	if err != nil {
		return false, err
	}
	b, ok := tok.(bool)
	if !ok {
		return false, errors.New("expected boolean")
	}
	return b, nil
}

func decodeStrictJSONInt(dec *json.Decoder) (int, error) {
	tok, err := dec.Token()
	if err != nil {
		return 0, err
	}
	num, ok := tok.(json.Number)
	if !ok {
		return 0, errors.New("expected integer")
	}
	s := string(num)
	if strings.ContainsAny(s, ".eE") {
		return 0, errors.New("expected integer")
	}
	return strconv.Atoi(s)
}

func decodeStrictJSONStringMap(dec *json.Decoder, maxLen int) (map[string]string, error) {
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errors.New("expected JSON object")
	}
	out := make(map[string]string)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, errors.New("invalid map key")
		}
		k, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("map keys must be strings")
		}
		if _, dup := out[k]; dup {
			return nil, errors.New("duplicate JSON object key")
		}
		v, err := decodeStrictJSONString(dec)
		if err != nil {
			return nil, errors.New("map values must be strings")
		}
		out[k] = v
		if len(out) > maxLen {
			return nil, errors.New("object exceeds maximum entries")
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return nil, errors.New("unterminated JSON object")
	}
	return out, nil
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

// VerifyPeerIdentity verifies non-CA status, exact single EKU (rejecting mixed
// ServerAuth+ClientAuth certificates), and exact single SPIFFE URI SAN.
func VerifyPeerIdentity(cert *x509.Certificate, wantSPIFFE string, wantUsage x509.ExtKeyUsage) error {
	if cert == nil {
		return errors.New("missing peer certificate")
	}
	if cert.IsCA {
		return errors.New("peer certificate must not be a CA")
	}
	if len(cert.ExtKeyUsage) != 1 || cert.ExtKeyUsage[0] != wantUsage || len(cert.UnknownExtKeyUsage) != 0 {
		return fmt.Errorf("peer certificate must carry exclusively EKU %d", wantUsage)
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

// FormatTimestampNano formats a UTC timestamp as RFC3339Nano (sub-second precision)
// for internal short-lived command deadlines so 1s timeouts are never truncated to ms.
func FormatTimestampNano(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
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

// IsValidKey validates the unified Slice A key grammar ^[A-Za-z0-9._:-]{1,128}$
// and explicitly rejects "." and "..".
func IsValidKey(key string) bool {
	if len(key) == 0 || len(key) > 128 || key == "." || key == ".." {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		ok := (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == ':' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

// IsValidSHA256Hex validates a strict 64-character lowercase hex SHA-256 digest.
func IsValidSHA256Hex(v string) bool {
	if len(v) != 64 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// IsValidUploadMode reports whether mode is "directory" or "file".
func IsValidUploadMode(mode string) bool {
	return mode == UploadModeDirectory || mode == UploadModeFile
}

// IsKnownUploadFailureCode reports whether code is a recognized deterministic
// daemon failure code for a failed UploadState. Unrecognized codes must NOT be
// defaulted to ARCHIVE_INVALID or trusted as confirmed failures.
func IsKnownUploadFailureCode(code string) bool {
	switch code {
	case ErrCodeUploadDeadlineExceeded,
		ErrCodeUploadTargetExists,
		ErrCodePayloadTooLarge,
		ErrCodeDigestMismatch,
		ErrCodeArchiveInvalid,
		ErrCodeSymlinkEscapesRoot,
		ErrCodeUnsupportedFileType,
		ErrCodePathNotFound,
		ErrCodeStopping,
		ErrCodeDeadlineExpired,
		ErrCodeIdleFenced,
		ErrCodeDaemonUnhealthy:
		return true
	default:
		return false
	}
}

// ExpectedUploadContentType returns the required Content-Type for mode.
func ExpectedUploadContentType(mode string) string {
	switch mode {
	case UploadModeDirectory:
		return ContentTypeGzip
	case UploadModeFile:
		return ContentTypeOctetStream
	default:
		return ""
	}
}

// NormalizeUploadTarget validates and canonicalizes X-AP-Upload-Target according to
// protocol §6.2: strips a single trailing slash, rejects "//", ".", "..", NUL,
// backslash, overlong paths, and enforces authorized roots per mode.
func NormalizeUploadTarget(mode, rawTarget string) (string, error) {
	if !IsValidUploadMode(mode) {
		return "", errors.New("invalid upload mode")
	}
	if rawTarget == "" || !utf8.ValidString(rawTarget) || strings.ContainsRune(rawTarget, 0) || strings.ContainsRune(rawTarget, '\\') {
		return "", errors.New("invalid upload target")
	}
	if !strings.HasPrefix(rawTarget, "/") {
		return "", errors.New("upload target must be an absolute path")
	}
	if strings.Contains(rawTarget, "//") {
		return "", errors.New("upload target must not contain empty path segments")
	}
	target := rawTarget
	if len(target) > 1 && strings.HasSuffix(target, "/") {
		target = strings.TrimSuffix(target, "/")
	}
	if len(target) > UploadMaxPathBytes {
		return "", errors.New("upload target exceeds maximum path length")
	}
	segs := strings.Split(target[1:], "/")
	if len(segs) > UploadMaxDepth {
		return "", errors.New("upload target exceeds maximum depth")
	}
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return "", errors.New("upload target contains invalid segment")
		}
	}
	if len(segs) < 2 || segs[0] != "work" {
		return "", errors.New("upload target must be within /work")
	}
	switch mode {
	case UploadModeDirectory:
		if segs[1] == "workspace" && len(segs) == 2 {
			return target, nil
		}
		if segs[1] == "inputs" && len(segs) >= 3 {
			return target, nil
		}
		return "", errors.New("directory upload target must be /work/workspace or /work/inputs/<subpath>")
	case UploadModeFile:
		if (segs[1] == "workspace" || segs[1] == "inputs") && len(segs) >= 3 {
			return target, nil
		}
		return "", errors.New("file upload target must be a subpath under /work/workspace or /work/inputs")
	default:
		return "", errors.New("invalid upload mode")
	}
}

// ParseFileQuery rejects partial URL decoding, duplicate paths and extra parameters.
func ParseFileQuery(raw string) (string, error) {
	q, err := url.ParseQuery(raw)
	if err != nil || len(q) != 1 || len(q["path"]) != 1 {
		return "", errors.New("expected exactly one path")
	}
	path := q.Get("path")
	return path, ValidateExportPath(path)
}

// ValidateExportPath checks a canonical relative POSIX path under /work for POST /v1/exports.
func ValidateExportPath(p string) error {
	segs, err := splitCanonicalRelativePath(p)
	if err != nil {
		return err
	}
	switch segs[0] {
	case "workspace", "outputs", "inputs":
		return nil
	default:
		return errors.New("export path must start with workspace, outputs, or inputs")
	}
}

// ValidateExportExclude checks a canonical relative exclude pattern for POST /v1/exports.
func ValidateExportExclude(e string) error {
	_, err := splitCanonicalRelativePath(e)
	return err
}

// ParseStrictExportRequest strictly parses and validates a POST /v1/exports JSON payload
// (UTF-8, single object, no duplicate or unknown keys, 1..64 paths, 0..32 exclude,
// format omitted or "tar+gzip", no trailing tokens) without depending on net/http.
func ParseStrictExportRequest(raw []byte) (ExportRequest, error) {
	if len(bytes.TrimSpace(raw)) == 0 || !utf8.Valid(raw) {
		return ExportRequest{}, errors.New("export request body must be valid UTF-8 JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return ExportRequest{}, errors.New("export request must be a JSON object")
	}
	var req ExportRequest
	seen := make(map[string]struct{}, 3)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return ExportRequest{}, errors.New("invalid export JSON")
		}
		key, ok := keyTok.(string)
		if !ok {
			return ExportRequest{}, errors.New("expected string JSON key")
		}
		if _, dup := seen[key]; dup {
			return ExportRequest{}, errors.New("duplicate export JSON key")
		}
		seen[key] = struct{}{}
		switch key {
		case "paths":
			list, err := decodeStrictJSONStringArray(dec, ExportMaxPaths)
			if err != nil {
				return ExportRequest{}, err
			}
			req.Paths = list
		case "exclude":
			list, err := decodeStrictJSONStringArray(dec, ExportMaxExcludes)
			if err != nil {
				return ExportRequest{}, err
			}
			req.Exclude = list
		case "format":
			valTok, err := dec.Token()
			if err != nil {
				return ExportRequest{}, errors.New("invalid format field")
			}
			val, ok := valTok.(string)
			if !ok {
				return ExportRequest{}, errors.New("format must be a string")
			}
			req.Format = val
		default:
			return ExportRequest{}, errors.New("unknown export JSON field")
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return ExportRequest{}, errors.New("malformed export JSON object")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return ExportRequest{}, errors.New("unexpected trailing tokens")
	}
	if len(req.Paths) < 1 || len(req.Paths) > ExportMaxPaths {
		return ExportRequest{}, errors.New("paths must contain between 1 and 64 entries")
	}
	if len(req.Exclude) > ExportMaxExcludes {
		return ExportRequest{}, errors.New("exclude must contain at most 32 entries")
	}
	if _, hasFormat := seen["format"]; hasFormat {
		if req.Format != ExportFormatTarGzip {
			return ExportRequest{}, errors.New("unsupported export format")
		}
	} else {
		req.Format = ExportFormatTarGzip
	}
	for _, p := range req.Paths {
		if err := ValidateExportPath(p); err != nil {
			return ExportRequest{}, err
		}
	}
	for _, ex := range req.Exclude {
		if err := ValidateExportExclude(ex); err != nil {
			return ExportRequest{}, err
		}
	}
	return req, nil
}

func decodeStrictJSONStringArray(dec *json.Decoder, maxLen int) ([]string, error) {
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('[') {
		return nil, errors.New("expected string array")
	}
	out := make([]string, 0)
	for dec.More() {
		itemTok, err := dec.Token()
		if err != nil {
			return nil, errors.New("invalid array element")
		}
		s, ok := itemTok.(string)
		if !ok {
			return nil, errors.New("array elements must be strings")
		}
		out = append(out, s)
		if len(out) > maxLen {
			return nil, errors.New("array exceeds maximum length")
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim(']') {
		return nil, errors.New("unterminated array")
	}
	return out, nil
}

func splitCanonicalRelativePath(p string) ([]string, error) {
	if p == "" || len(p) > UploadMaxPathBytes || !utf8.ValidString(p) || strings.ContainsRune(p, 0) || strings.ContainsRune(p, '\\') {
		return nil, errors.New("invalid relative path")
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.Contains(p, "//") {
		return nil, errors.New("path must be canonical and relative")
	}
	segs := strings.Split(p, "/")
	if len(segs) > UploadMaxDepth {
		return nil, errors.New("path exceeds maximum depth")
	}
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return nil, errors.New("path contains invalid segment")
		}
	}
	return segs, nil
}
