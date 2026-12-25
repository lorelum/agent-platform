package daemonv1

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

	PathReady         = "/v1/ready"
	PathStatus        = "/v1/status"
	PathIdleFence     = "/v1/lifecycle/idle-fence"
	PathStop          = "/v1/lifecycle/stop"
	PathUploadsPrefix = "/v1/uploads/"
	PathExports       = "/v1/exports"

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

	UploadStatusReceiving = "receiving"
	UploadStatusCommitted = "committed"
	UploadStatusFailed    = "failed"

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
