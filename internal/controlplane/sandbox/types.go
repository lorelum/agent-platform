// Package sandbox owns the Slice A offline ephemeral Sandbox lifecycle,
// caller quotas, idempotent create-key admission, per-instance single-writer
// orchestration, crash recovery, and resource reclamation.
package sandbox

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

const (
	ContractVersion = "v1"

	StateQueued       = "queued"
	StateProvisioning = "provisioning"
	StateReady        = "ready"
	StateTerminating  = "terminating"
	StateTerminated   = "terminated"
	StateCancelled    = "cancelled"

	ReasonCancelledInQueue            = "cancelled_in_queue"
	ReasonQueueTimeout                = "queue_timeout"
	ReasonProvisioningFailed          = "provisioning_failed"
	ReasonGatewayCapacityExhausted    = "gateway_capacity_exhausted"
	ReasonGatewayUnavailable          = "gateway_unavailable"
	ReasonGatewayRegistrationUnknown  = "gateway_registration_unknown"
	ReasonProvisioningTimeout         = "provisioning_timeout"
	ReasonCancelledDuringProvisioning = "cancelled_during_provisioning"
	ReasonDeletedByCaller             = "deleted_by_caller"
	ReasonIdleTimeout                 = "idle_timeout"
	ReasonDeadlineExceeded            = "deadline_exceeded"
	ReasonPodLost                     = "pod_lost"
	ReasonOOMKilled                   = "oom_killed"
	ReasonDaemonUnhealthy             = "daemon_unhealthy"
	ReasonWriteFenceTimeout           = "write_fence_timeout"

	OpNeverStarted  = "never_started"
	OpAlreadyExists = "already_exists"
	OpRejected      = "rejected"
	OpSucceeded     = "succeeded"
	OpUnknown       = "unknown"

	PodPhasePending   = "Pending"
	PodPhaseRunning   = "Running"
	PodPhaseSucceeded = "Succeeded"
	PodPhaseFailed    = "Failed"
	PodPhaseUnknown   = "Unknown"

	NetworkNone            = daemonv1.NetworkNone
	NetworkGatewayOnly     = daemonv1.NetworkGatewayOnly
	NetworkInternet        = daemonv1.NetworkInternet
	NetworkInternetGateway = daemonv1.NetworkInternetGateway
	PlatformLinuxAMD64     = "linux/amd64"

	GatewayMaxRequestsMin   = 1
	GatewayMaxRequestsMax   = 10000
	GatewayMaxConcurrentMin = 1
	GatewayMaxConcurrentMax = 32

	ResourceProfileStandard           = "standard"
	StandardCPURequestMillis    int64 = 1000
	StandardCPULimitMillis      int64 = 2000
	StandardMemoryRequestMiB    int64 = 2048
	StandardMemoryLimitMiB      int64 = 4096
	StandardEphemeralRequestMiB int64 = 2048
	StandardEphemeralLimitMiB   int64 = 4096
	StandardWorkVolumeMiB       int64 = 4096
	StandardDaemonStateMiB      int64 = 256

	DefaultQueueTimeoutSeconds        = 300
	MinQueueTimeoutSeconds            = 10
	MaxQueueTimeoutSeconds            = 600
	DefaultProvisioningTimeoutSeconds = 120
	MinProvisioningTimeoutSeconds     = 30
	MaxProvisioningTimeoutSeconds     = 300
	DefaultIdleTimeoutSeconds         = 300
	MinIdleTimeoutSeconds             = 30
	MaxIdleTimeoutSeconds             = 1800
	DefaultTTLSeconds                 = 1800
	MinTTLSeconds                     = 60
	DefaultMaxTTLSeconds              = 7200
	MaxTTLSeconds                     = 28800

	RetentionHours   = 24
	RetentionWindow  = RetentionHours * time.Hour
	DefaultListLimit = 20
	MaxListLimit     = 100
	MaxLabelsCount   = 8
	MaxLabelValBytes = 64

	QueueFullRetryAfterSeconds = 5

	// Slice A frozen limits advertised in GET /v1/sandbox/capabilities.
	UploadDirCompressedMaxBytes   int64 = 128 << 20
	UploadDirUncompressedMaxBytes int64 = 512 << 20
	UploadFileMaxBytes            int64 = 128 << 20
	ExportUncompressedMaxBytes    int64 = 512 << 20
	ExecStdinMaxBytes             int64 = 1 << 20
	ExecWaitMaxMs                       = 30000
	LogTotalRetainedMaxBytes      int64 = 192 << 20
	LogStreamRetainedMaxBytes     int64 = 16 << 20
	LogSliceMaxBytes              int64 = 4 << 20
)

var (
	keyRe      = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	labelKeyRe = regexp.MustCompile(`^[a-z0-9._-]{1,32}$`)
	nameRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

	ErrNotFound                   = errors.New("sandbox not found")
	ErrInvalidArgument            = errors.New("invalid sandbox request")
	ErrCapabilityForbidden        = errors.New("sandbox capability forbidden")
	ErrIdempotencyConflict        = errors.New("sandbox idempotency conflict")
	ErrInternetCapabilityDisabled = errors.New("sandbox internet capability is not enabled")
	ErrModelCapabilityDisabled    = errors.New("sandbox model capability is not enabled")
	ErrQuotaExceeded              = errors.New("sandbox quota permanently exceeded")
	ErrQueueFull                  = errors.New("sandbox queue is full")
	ErrUnavailable                = errors.New("sandbox service unavailable")
)

// ValidationError wraps ErrInvalidArgument with a sanitized client-facing message.
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string { return e.Message }
func (e *ValidationError) Unwrap() error { return ErrInvalidArgument }

func invalidArg(msg string) error { return &ValidationError{Message: msg} }

// ValidName checks the shared grammar for caller IDs, templates and resource profiles.
func ValidName(name string) bool { return nameRe.MatchString(name) }

// IsValidKey checks the unified A1 key grammar (disallowing "." and "..").
func IsValidKey(key string) bool {
	if key == "." || key == ".." {
		return false
	}
	return keyRe.MatchString(key)
}

// IsValidState checks whether s is one of the six Sandbox states.
func IsValidState(s string) bool {
	switch s {
	case StateQueued, StateProvisioning, StateReady, StateTerminating, StateTerminated, StateCancelled:
		return true
	default:
		return false
	}
}

// IsTerminalState reports whether state is a finalized end state.
func IsTerminalState(s string) bool {
	return s == StateTerminated || s == StateCancelled
}

// IsActiveState reports whether state counts toward active concurrency slots.
func IsActiveState(s string) bool {
	return s == StateProvisioning || s == StateReady || s == StateTerminating
}

// CallerGatewayPolicy applies one exact model allowlist and shared limits per sandbox.
type CallerGatewayPolicy struct {
	Models        []string `json:"models"`
	MaxRequests   int      `json:"maxRequests"`
	MaxConcurrent int      `json:"maxConcurrent"`
}

// Keep the authorization and its persisted fingerprint in the same canonical order.
func gatewayProtocols() []string {
	return []string{"chat", "messages", "responses"}
}

// canonicalGatewayPolicyPayload uses ascending Unicode code point key order and
// contains only non-secret policy bounds (never credentials or cluster IPs).
type canonicalGatewayPolicyPayload struct {
	MaxConcurrent int      `json:"maxConcurrent"`
	MaxRequests   int      `json:"maxRequests"`
	Models        []string `json:"models"`
	Protocols     []string `json:"protocols"`
}

// ComputeGatewayPolicyFingerprint returns the canonical "sha256:<hex>" binding
// for the protocol set, sorted unique model names and shared quotas.
func ComputeGatewayPolicyFingerprint(p *CallerGatewayPolicy) string {
	if p == nil {
		return ""
	}
	models := slices.Clone(p.Models)
	slices.Sort(models)
	models = slices.Compact(models)
	payload := canonicalGatewayPolicyPayload{
		MaxConcurrent: p.MaxConcurrent,
		MaxRequests:   p.MaxRequests,
		Models:        models,
		Protocols:     gatewayProtocols(),
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(payload)
	canonical := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	sum := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func sandboxGatewayAuthID(sandboxID string) string { return "sbx-" + sandboxID }

// CallerPolicy defines a configured caller's quotas and optional network permissions.
type CallerPolicy struct {
	CallerID      string               `json:"callerId"`
	MaxActive     int                  `json:"maxActive"`
	MaxQueued     int                  `json:"maxQueued"`
	AllowInternet bool                 `json:"allowInternet"`
	Gateway       *CallerGatewayPolicy `json:"gateway"`
}

// TemplateSpec defines a configured pinned Slice A template.
type TemplateSpec struct {
	Name              string            `json:"name"`
	Platform          string            `json:"platform"`
	ImageDigest       string            `json:"imageDigest"`
	DaemonImageDigest string            `json:"daemonImageDigest"`
	UID               int64             `json:"uid"`
	GID               int64             `json:"gid"`
	DefaultWorkdir    string            `json:"defaultWorkdir"`
	DefaultNetwork    string            `json:"defaultNetwork"`
	ResourceProfile   string            `json:"resourceProfile"`
	DefaultEnv        map[string]string `json:"defaultEnv"`
}

// TemplateSnapshot is the immutable template and resource snapshot stored on a Sandbox.
type TemplateSnapshot struct {
	Name                string `json:"name"`
	Platform            string `json:"platform"`
	ImageDigest         string `json:"imageDigest"`
	DaemonImageDigest   string `json:"daemonImageDigest"`
	UID                 int64  `json:"uid"`
	GID                 int64  `json:"gid"`
	DefaultWorkdir      string `json:"defaultWorkdir"`
	CPUMillis           int64  `json:"cpuMillis"`
	MemoryMiB           int64  `json:"memoryMiB"`
	EphemeralStorageMiB int64  `json:"ephemeralStorageMiB"`
	WorkVolumeMiB       int64  `json:"workVolumeMiB"`
}

// ResourceProfile describes a resource profile advertised in capabilities.
type ResourceProfile struct {
	Name                string `json:"name"`
	CPUMillis           int64  `json:"cpuMillis"`
	MemoryMiB           int64  `json:"memoryMiB"`
	EphemeralStorageMiB int64  `json:"ephemeralStorageMiB"`
	WorkVolumeMiB       int64  `json:"workVolumeMiB"`
	DaemonStateMiB      int64  `json:"daemonStateMiB"`
}

// RangeLimit describes a bounded integer configuration parameter.
type RangeLimit struct {
	Default int `json:"default"`
	Min     int `json:"min"`
	Max     int `json:"max"`
}

// QuotasView reports effective caller and global caps in GET /v1/sandbox/capabilities.
type QuotasView struct {
	CallerMaxActive int `json:"callerMaxActive"`
	CallerMaxQueued int `json:"callerMaxQueued"`
	GlobalMaxActive int `json:"globalMaxActive"`
	GlobalMaxQueued int `json:"globalMaxQueued"`
}

// LimitsView reports Slice A limits in GET /v1/sandbox/capabilities.
type LimitsView struct {
	QueueTimeoutSeconds           RangeLimit `json:"queueTimeoutSeconds"`
	ProvisioningTimeoutSeconds    RangeLimit `json:"provisioningTimeoutSeconds"`
	IdleTimeoutSeconds            RangeLimit `json:"idleTimeoutSeconds"`
	TTLSeconds                    RangeLimit `json:"ttlSeconds"`
	ExecTimeoutSeconds            RangeLimit `json:"execTimeoutSeconds"`
	RetentionHours                int        `json:"retentionHours"`
	UploadDirCompressedMaxBytes   int64      `json:"uploadDirCompressedMaxBytes"`
	UploadDirUncompressedMaxBytes int64      `json:"uploadDirUncompressedMaxBytes"`
	UploadFileMaxBytes            int64      `json:"uploadFileMaxBytes"`
	ExportUncompressedMaxBytes    int64      `json:"exportUncompressedMaxBytes"`
	ExecStdinMaxBytes             int64      `json:"execStdinMaxBytes"`
	ExecWaitMaxMs                 int        `json:"execWaitMaxMs"`
	LogTotalRetainedMaxBytes      int64      `json:"logTotalRetainedMaxBytes"`
	LogStreamRetainedMaxBytes     int64      `json:"logStreamRetainedMaxBytes"`
	LogSliceMaxBytes              int64      `json:"logSliceMaxBytes"`
}

// CapabilitiesGatewayView projects the caller's effective per-sandbox gateway grant.
type CapabilitiesGatewayView struct {
	Models        []string `json:"models"`
	Protocols     []string `json:"protocols"`
	MaxRequests   int      `json:"maxRequests"`
	MaxConcurrent int      `json:"maxConcurrent"`
}

// CapabilitiesView is the response body of GET /v1/sandbox/capabilities.
type CapabilitiesView struct {
	ContractVersion        string                   `json:"contractVersion"`
	CallerID               string                   `json:"callerId"`
	ModelCapabilityEnabled bool                     `json:"modelCapabilityEnabled"`
	Gateway                *CapabilitiesGatewayView `json:"gateway"`
	AllowedNetworks        []string                 `json:"allowedNetworks"`
	ResourceProfiles       []ResourceProfile        `json:"resourceProfiles"`
	Quotas                 QuotasView               `json:"quotas"`
	Limits                 LimitsView               `json:"limits"`
}

// RequestDefaults captures the original default values active at creation time
// so idempotency replays after template/config changes fill omitted fields from
// original defaults rather than from original explicit overrides.
type RequestDefaults struct {
	ResourceProfile            string `json:"resourceProfile"`
	Network                    string `json:"network"`
	QueueTimeoutSeconds        int    `json:"queueTimeoutSeconds"`
	ProvisioningTimeoutSeconds int    `json:"provisioningTimeoutSeconds"`
	IdleTimeoutSeconds         int    `json:"idleTimeoutSeconds"`
	TTLSeconds                 int    `json:"ttlSeconds"`
}

// CreateRequest is the raw parsed POST /v1/sandboxes payload (pointers preserve omitted vs explicit).
type CreateRequest struct {
	Template                   string            `json:"template"`
	ResourceProfile            *string           `json:"resourceProfile,omitempty"`
	Network                    *string           `json:"network,omitempty"`
	QueueTimeoutSeconds        *int              `json:"queueTimeoutSeconds,omitempty"`
	ProvisioningTimeoutSeconds *int              `json:"provisioningTimeoutSeconds,omitempty"`
	IdleTimeoutSeconds         *int              `json:"idleTimeoutSeconds,omitempty"`
	TTLSeconds                 *int              `json:"ttlSeconds,omitempty"`
	Labels                     map[string]string `json:"labels,omitempty"`
}

// ValidateSyntax checks structural/syntactic request constraints without
// consulting current template or quota configuration (so idempotency lookup can run first).
func (r CreateRequest) ValidateSyntax() error {
	if strings.TrimSpace(r.Template) == "" || len(r.Template) > 64 {
		return invalidArg("template is required")
	}
	if r.ResourceProfile != nil && !ValidName(*r.ResourceProfile) {
		return invalidArg("invalid resourceProfile")
	}
	if r.Network != nil {
		if !daemonv1.IsValidNetwork(*r.Network) {
			return invalidArg("invalid network")
		}
	}
	if r.QueueTimeoutSeconds != nil && (*r.QueueTimeoutSeconds < MinQueueTimeoutSeconds || *r.QueueTimeoutSeconds > MaxQueueTimeoutSeconds) {
		return invalidArg("queueTimeoutSeconds out of range")
	}
	if r.ProvisioningTimeoutSeconds != nil && (*r.ProvisioningTimeoutSeconds < MinProvisioningTimeoutSeconds || *r.ProvisioningTimeoutSeconds > MaxProvisioningTimeoutSeconds) {
		return invalidArg("provisioningTimeoutSeconds out of range")
	}
	if r.IdleTimeoutSeconds != nil && (*r.IdleTimeoutSeconds < MinIdleTimeoutSeconds || *r.IdleTimeoutSeconds > MaxIdleTimeoutSeconds) {
		return invalidArg("idleTimeoutSeconds out of range")
	}
	if r.TTLSeconds != nil && (*r.TTLSeconds < MinTTLSeconds || *r.TTLSeconds > MaxTTLSeconds) {
		return invalidArg("ttlSeconds out of range")
	}
	return validateLabels(r.Labels)
}

func validateLabels(labels map[string]string) error {
	if len(labels) > MaxLabelsCount {
		return invalidArg("labels exceeds maximum of 8 entries")
	}
	for k, v := range labels {
		if !labelKeyRe.MatchString(k) {
			return invalidArg("invalid label key")
		}
		if len(v) > MaxLabelValBytes || !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
			return invalidArg("invalid label value")
		}
	}
	return nil
}

// canonicalCreatePayload defines keys in strict ascending Unicode code point order.
type canonicalCreatePayload struct {
	IdleTimeoutSeconds         int               `json:"idleTimeoutSeconds"`
	Labels                     map[string]string `json:"labels"`
	Network                    string            `json:"network"`
	ProvisioningTimeoutSeconds int               `json:"provisioningTimeoutSeconds"`
	QueueTimeoutSeconds        int               `json:"queueTimeoutSeconds"`
	ResourceProfile            string            `json:"resourceProfile"`
	Template                   string            `json:"template"`
	TTLSeconds                 int               `json:"ttlSeconds"`
}

// ComputeCreateFingerprint fills omitted fields from defaults and computes
// "sha256:" + lowerHex(SHA256(canonicalUTF8JSON)) with no HTML escaping.
func ComputeCreateFingerprint(req CreateRequest, defaults RequestDefaults) (string, error) {
	labels := req.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	network := defaults.Network
	if req.Network != nil {
		network = *req.Network
	}
	profile := defaults.ResourceProfile
	if req.ResourceProfile != nil {
		profile = *req.ResourceProfile
	}
	queueTimeout := defaults.QueueTimeoutSeconds
	if req.QueueTimeoutSeconds != nil {
		queueTimeout = *req.QueueTimeoutSeconds
	}
	provTimeout := defaults.ProvisioningTimeoutSeconds
	if req.ProvisioningTimeoutSeconds != nil {
		provTimeout = *req.ProvisioningTimeoutSeconds
	}
	idleTimeout := defaults.IdleTimeoutSeconds
	if req.IdleTimeoutSeconds != nil {
		idleTimeout = *req.IdleTimeoutSeconds
	}
	ttl := defaults.TTLSeconds
	if req.TTLSeconds != nil {
		ttl = *req.TTLSeconds
	}
	payload := canonicalCreatePayload{
		IdleTimeoutSeconds:         idleTimeout,
		Labels:                     labels,
		Network:                    network,
		ProvisioningTimeoutSeconds: provTimeout,
		QueueTimeoutSeconds:        queueTimeout,
		ResourceProfile:            profile,
		Template:                   req.Template,
		TTLSeconds:                 ttl,
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return "", fmt.Errorf("encode canonical create payload: %w", err)
	}
	canonical := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	sum := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// Sandbox is the persistent lifecycle record in SQLite.
type Sandbox struct {
	ID                          string
	CallerID                    string
	CreateKey                   string
	RequestFingerprint          string
	CreationID                  string
	RequestDefaults             RequestDefaults
	TemplateName                string
	Network                     string
	ResourceProfile             string
	TemplateSnapshot            TemplateSnapshot
	TemplateEnv                 map[string]string
	Labels                      map[string]string
	QueueTimeoutSeconds         int
	ProvisioningTimeoutSeconds  int
	IdleTimeoutSeconds          int
	TTLSeconds                  int
	DaemonExecMaxTimeoutSeconds int

	State             string
	TerminationReason string
	WriteFenced       bool

	CreatedAt              string
	QueueDeadlineAt        string
	DequeuedAt             string
	ProvisioningDeadlineAt string
	ReadyAt                string
	DeadlineAt             string
	CancelRequestedAt      string
	TerminatedAt           string
	CleanedAt              string
	RetentionExpiresAt     string

	SecretName    string
	SecretUID     string
	SecretOp      string
	SecretCleaned bool

	PodName    string
	PodUID     string
	PodOp      string
	PodCleaned bool

	GatewayPolicyFingerprint string
	GatewayAuthOp            string
	GatewayInstanceID        string
	GatewayTokenSHA256       string
	GatewayAuthCleaned       bool

	UnresolvedSince  string
	UnresolvedDetail string
	UpdatedAt        string
}

// SandboxView is the public HTTP JSON representation (A3.4).
type SandboxView struct {
	ID                    string            `json:"id"`
	CreateKey             string            `json:"createKey"`
	State                 string            `json:"state"`
	TerminationReason     *string           `json:"terminationReason"`
	WriteFenced           bool              `json:"writeFenced"`
	Network               string            `json:"network"`
	ResourceProfile       string            `json:"resourceProfile"`
	TemplateSnapshot      TemplateSnapshot  `json:"templateSnapshot"`
	Labels                map[string]string `json:"labels"`
	PodUID                *string           `json:"podUid"`
	CreatedAt             string            `json:"createdAt"`
	QueueDeadlineAt       string            `json:"queueDeadlineAt"`
	DequeuedAt            *string           `json:"dequeuedAt"`
	ReadyAt               *string           `json:"readyAt"`
	DeadlineAt            *string           `json:"deadlineAt"`
	IdleTimeoutSeconds    int               `json:"idleTimeoutSeconds"`
	ExecMaxTimeoutSeconds *int              `json:"execMaxTimeoutSeconds"`
	CancelRequestedAt     *string           `json:"cancelRequestedAt"`
	TerminatedAt          *string           `json:"terminatedAt"`
	RetentionExpiresAt    *string           `json:"retentionExpiresAt"`
	ContentAvailable      bool              `json:"contentAvailable"`
}

// CreateKeyView is the response body of GET /v1/sandbox/create-keys/{createKey}.
type CreateKeyView struct {
	CreateKey          string      `json:"createKey"`
	RequestFingerprint string      `json:"requestFingerprint"`
	Sandbox            SandboxView `json:"sandbox"`
}

// SandboxPage is the paginated result of GET /v1/sandboxes.
type SandboxPage struct {
	Items      []SandboxView `json:"items"`
	NextCursor *string       `json:"nextCursor"`
}

// ToView converts an internal Sandbox record to the public HTTP view.
func (s Sandbox) ToView(maxExecTimeoutSeconds int) SandboxView {
	labels := make(map[string]string, len(s.Labels))
	for k, v := range s.Labels {
		labels[k] = v
	}
	var execLimit *int
	if s.ReadyAt != "" {
		execLimit = new(min(maxExecTimeoutSeconds, s.DaemonExecMaxTimeoutSeconds))
	}
	return SandboxView{
		ID:                    s.ID,
		CreateKey:             s.CreateKey,
		State:                 s.State,
		TerminationReason:     strPtrOrNil(s.TerminationReason),
		WriteFenced:           s.WriteFenced,
		Network:               s.Network,
		ResourceProfile:       s.ResourceProfile,
		TemplateSnapshot:      s.TemplateSnapshot,
		Labels:                labels,
		PodUID:                strPtrOrNil(s.PodUID),
		CreatedAt:             s.CreatedAt,
		QueueDeadlineAt:       s.QueueDeadlineAt,
		DequeuedAt:            strPtrOrNil(s.DequeuedAt),
		ReadyAt:               strPtrOrNil(s.ReadyAt),
		DeadlineAt:            strPtrOrNil(s.DeadlineAt),
		IdleTimeoutSeconds:    s.IdleTimeoutSeconds,
		ExecMaxTimeoutSeconds: execLimit,
		CancelRequestedAt:     strPtrOrNil(s.CancelRequestedAt),
		TerminatedAt:          strPtrOrNil(s.TerminatedAt),
		RetentionExpiresAt:    strPtrOrNil(s.RetentionExpiresAt),
		ContentAvailable:      s.State == StateReady,
	}
}

func strPtrOrNil(v string) *string {
	if v == "" {
		return nil
	}
	out := v
	return &out
}

// FormatTimestamp formats a UTC timestamp at second precision matching A2 daemonv1.
func FormatTimestamp(t time.Time) string {
	return daemonv1.FormatTimestamp(t)
}

func parseTimestamp(v string) (time.Time, error) {
	return time.Parse(time.RFC3339, v)
}

func newSandboxID() string {
	return strings.ToLower(uuid.NewString())
}

func newCreationID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate sandbox creation id: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}
