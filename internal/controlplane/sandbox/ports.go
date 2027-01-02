package sandbox

import (
	"context"
	"errors"
	"io"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

// AcceptParams supplies validated creation inputs for the atomic SQLite admission transaction.
type AcceptParams struct {
	CallerID  string
	CreateKey string
	Request   CreateRequest
	// PrepareNew is called inside the write transaction ONLY when (callerId, createKey)
	// does not yet exist. It validates current policy/template/permanent quota and builds
	// the new Sandbox record to insert.
	PrepareNew func(caller CallerPolicy, tmpl *TemplateSpec, daemonReady bool, globalQueued, callerQueued int) (Sandbox, error)
}

// ActiveSandboxRef is a lightweight scheduling projection of a non-terminal,
// non-queued Sandbox (avoids decoding snapshot JSON on every scheduler pass).
type ActiveSandboxRef struct {
	ID                  string
	State               string
	UnresolvedSince     string
	PhysicalCleaned     bool
	UnknownRegistration bool
	HasPendingUpload    bool
	HasPendingExec      bool
}

// DequeueDecision returns the caller's current authorization, active limit,
// and (for gateway-only) canonical policy fingerprint at dequeue time.
type DequeueDecision struct {
	Authorized               bool
	MaxActive                int
	GatewayPolicyFingerprint string
}

// ListFilter scopes GET /v1/sandboxes to a single caller and optional state and labels.
type ListFilter struct {
	CallerID string
	Labels   map[string]string
	State    string
	Limit    int
	Cursor   string
}

// StoredPage holds domain records and optional next cursor returned by Store.ListSandboxes.
type StoredPage struct {
	Items      []Sandbox
	NextCursor string
}

// Store is the consumer-defined narrow persistence port owned by the sandbox domain.
type Store interface {
	AuthenticateSandboxCaller(context.Context, [32]byte) (string, error)
	ActiveSandboxCaller(context.Context, string) (CallerPolicy, error)
	ListSandboxCallers(context.Context) ([]Caller, error)
	GetSandboxCaller(context.Context, string) (Caller, error)
	ChangeSandboxCaller(context.Context, CallerChange) (Caller, string, error)
	GetSandboxDaemon(context.Context) (ManagedDaemon, error)
	PutSandboxDaemon(ctx context.Context, imageDigest string, revision int64) (ManagedDaemon, error)
	ListManagedSandboxTemplates(context.Context) ([]ManagedTemplate, error)
	GetManagedSandboxTemplate(ctx context.Context, name string) (ManagedTemplate, error)
	CreateSandboxTemplate(ctx context.Context, tmpl ManagedTemplate) (ManagedTemplate, error)
	UpdateSandboxTemplate(ctx context.Context, name string, patch TemplatePatch) (ManagedTemplate, error)
	ListActiveSandboxTemplates(context.Context) ([]TemplateSpec, error)
	GetActiveSandboxTemplate(ctx context.Context, name string) (TemplateSpec, error)
	AcceptSandbox(ctx context.Context, params AcceptParams) (Sandbox, bool, error)
	SandboxExistsForCaller(ctx context.Context, callerID, id string) error
	SandboxExecExistsForCaller(ctx context.Context, callerID, sandboxID, execID string) error
	GetSandbox(ctx context.Context, callerID, id string) (Sandbox, error)
	GetSandboxByCreateKey(ctx context.Context, callerID, createKey string) (Sandbox, error)
	GetSandboxInternal(ctx context.Context, id string) (Sandbox, error)
	ListSandboxes(ctx context.Context, filter ListFilter) (StoredPage, error)
	ListSandboxExecs(ctx context.Context, callerID, sandboxID string, limit int, cursor string) ([]ExecRecord, string, error)
	RequestDeleteSandbox(ctx context.Context, callerID, id string, now time.Time) (Sandbox, int, error)

	ClaimNextQueuedSandbox(ctx context.Context, now time.Time, globalMaxActive int, callerPolicy func(caller CallerPolicy, network string) DequeueDecision) (bool, error)
	ListActiveSandboxes(ctx context.Context) ([]ActiveSandboxRef, error)

	BeginGatewayAuthRegister(ctx context.Context, id, instanceID, tokenSHA256 string, now time.Time) (bool, error)
	ConfirmGatewayAuthRegister(ctx context.Context, id, instanceID string, now time.Time) error
	RejectGatewayAuthRegister(ctx context.Context, id, reason string, now time.Time) error
	MarkSandboxGatewayAuthCleaned(ctx context.Context, id string, now time.Time) error

	BeginSecretCreate(ctx context.Context, id string, now time.Time) (bool, error)
	RecordSecretOutcome(ctx context.Context, id, op, uid string, cleaned bool, now time.Time) error
	BeginPodCreate(ctx context.Context, id string, now time.Time) (bool, error)
	RecordPodOutcome(ctx context.Context, id, op, uid string, cleaned bool, now time.Time) error

	MarkSandboxReady(ctx context.Context, id, podUID string, daemonLimit int, now time.Time) (bool, error)
	TransitionSandboxTerminating(ctx context.Context, id, fromState, reason string, podCleaned bool, now time.Time) (bool, error)
	SetSandboxTerminationReasonIfUnset(ctx context.Context, id, reason string, now time.Time) error
	MarkSandboxPodCleaned(ctx context.Context, id string, now time.Time) error
	MarkSandboxSecretCleaned(ctx context.Context, id string, now time.Time) error
	FinalizeSandboxTerminated(ctx context.Context, id string, now time.Time) (bool, error)

	MarkSandboxUnresolved(ctx context.Context, id, detail string, now time.Time) (bool, error)
	ClearSandboxUnresolved(ctx context.Context, id string, now time.Time) error
	PurgeExpiredSandboxes(ctx context.Context, now time.Time) (int64, error)

	// A4 upload persistence & crash recovery (attempt-scoped strict CAS).
	RecoverPendingUploadsOnStartup(ctx context.Context, now time.Time) (int64, error)
	BeginSandboxUpload(ctx context.Context, params BeginUploadParams) (BeginUploadResult, error)
	GetSandboxUpload(ctx context.Context, callerID, sandboxID, uploadKey string) (UploadRecord, Sandbox, error)
	GetPendingSandboxUpload(ctx context.Context, sandboxID string) (UploadRecord, bool, error)
	RollbackStartingUpload(ctx context.Context, sandboxID, uploadKey, attemptID string) (bool, error)
	CompleteUploadCommitted(ctx context.Context, sandboxID, uploadKey, attemptID string, receipt daemonv1.UploadState, clearFence bool, now time.Time) (bool, error)
	CompleteUploadFailed(ctx context.Context, sandboxID, uploadKey, attemptID, source, errorCode string, clearFence bool, now time.Time) (bool, error)
	MarkUploadUnknownAndFence(ctx context.Context, sandboxID, uploadKey, attemptID string, now time.Time) (bool, error)
	ExpirePendingUploadAndTerminate(ctx context.Context, sandboxID, uploadKey, attemptID, reason string, now time.Time) (bool, error)
	MarkSandboxStartingUploadsUnknown(ctx context.Context, sandboxID string, now time.Time) error

	// A5 exec persistence, idempotent dispatch fencing, monotonic sync & crash recovery.
	RecoverPendingExecsOnStartup(ctx context.Context, now time.Time) (int64, error)
	BeginSandboxExec(ctx context.Context, params BeginExecParams) (BeginExecResult, error)
	GetSandboxExecByID(ctx context.Context, callerID, sandboxID, execID string) (ExecRecord, Sandbox, error)
	GetSandboxExecByKey(ctx context.Context, callerID, sandboxID, opKey string) (ExecRecord, Sandbox, error)
	GetPendingUnconfirmedExec(ctx context.Context, sandboxID string) (ExecRecord, bool, error)
	ListNonTerminalSandboxExecs(ctx context.Context, sandboxID string, limit int) ([]ExecRecord, error)
	RollbackStartingExec(ctx context.Context, sandboxID, execID string) (bool, error)
	ApplyObservedExecState(ctx context.Context, sandboxID, execID string, state daemonv1.ExecState, clearFence bool, now time.Time) (ExecRecord, bool, error)
	ApplyObservedExecStatesBatch(ctx context.Context, sandboxID string, states []daemonv1.ExecState, clearFence bool, now time.Time) (int, error)
	MarkExecNotStarted(ctx context.Context, sandboxID, execID, errorCode string, clearFence bool, now time.Time) (ExecRecord, bool, error)
	MarkExecUnknownAndFence(ctx context.Context, sandboxID, execID string, now time.Time) (bool, error)
	ExpirePendingExecAndTerminate(ctx context.Context, sandboxID, execID, reason string, now time.Time) (bool, error)
	MarkSandboxExecsLostOnPodLoss(ctx context.Context, sandboxID string, includeUnknown bool, now time.Time) error
}

// Runtime errors mapped from the Kubernetes/daemon adapter without leaking k8s.io types.
var (
	ErrRuntimeTLSNotConfigured  = errors.New("sandbox TLS trust not configured")
	ErrRuntimePodNotFound       = errors.New("sandbox Pod not found")
	ErrRuntimeOwnershipMismatch = errors.New("sandbox Pod ownership mismatch")
	ErrRuntimePodUIDMismatch    = errors.New("sandbox Pod UID mismatch")
	ErrRuntimePodNotRunning     = errors.New("sandbox Pod is not running")
	ErrRuntimeTLSIdentity       = errors.New("sandbox daemon TLS identity failed")
	ErrRuntimeDaemonUnreachable = errors.New("sandbox daemon unreachable")
	ErrRuntimeDaemonTimeout     = errors.New("sandbox daemon request timed out")
	ErrRuntimeIdentityInvalid   = errors.New("sandbox daemon identity or contract invalid")
	ErrRuntimePreDialFailed     = errors.New("sandbox pre-dial check failed before contacting daemon")
	ErrRuntimeSecretInvalid     = errors.New("sandbox instance Secret missing, mismatched, or tampered")
)

type preDialRuntimeError struct{ err error }

func (e preDialRuntimeError) Error() string        { return e.err.Error() }
func (e preDialRuntimeError) Unwrap() error        { return e.err }
func (e preDialRuntimeError) Is(target error) bool { return target == ErrRuntimePreDialFailed }

// WrapPreDialError tags a runtime error proven to occur BEFORE any network dial to daemon.
func WrapPreDialError(err error) error {
	if err == nil {
		return nil
	}
	return preDialRuntimeError{err: err}
}

// DaemonAPIError wraps a structured non-2xx daemon error response.
type DaemonAPIError struct {
	StatusCode int
	Body       daemonv1.ErrorResponse
}

func (e *DaemonAPIError) Error() string {
	return "sandbox daemon HTTP error: " + e.Body.Code
}

// GatewayAuthorization is the domain-owned temporary execution-plane grant registered
// for a single gateway-only Sandbox. Only the SHA-256 digest of the token crosses this port.
type GatewayAuthorization struct {
	TokenSHA256   string
	Protocols     []string
	Models        []string
	MaxRequests   int
	MaxConcurrent int
	ExpiresAt     time.Time
}

// GatewayRegisterOutcome classifies a single-shot PUT /admin/executions/{id}/authorization call.
type GatewayRegisterOutcome struct {
	CapacityExhausted bool   // only a confirmed registry_full rejection
	Outcome           string // OpSucceeded, OpRejected, OpUnknown
	InstanceID        string
	Err               error
}

// GatewayRevokeOutcome classifies a DELETE /admin/executions/{id}/authorization call.
type GatewayRevokeOutcome struct {
	Outcome string // OpSucceeded, OpUnknown
	Err     error
}

// GatewayAuthorizer is the narrow domain port for gateway execution-plane authorization.
type GatewayAuthorizer interface {
	ExecutionInstance(ctx context.Context) (string, error)
	RegisterSandboxAuthorization(ctx context.Context, authID string, auth GatewayAuthorization) GatewayRegisterOutcome
	RevokeSandboxAuthorization(ctx context.Context, authID string) GatewayRevokeOutcome
}

// GatewayExecCredentials carries transient per-exec gateway credentials over mTLS headers.
type GatewayExecCredentials struct {
	URL   string
	Token string
}

// PodSpec is the domain-owned Pod rendering input passed to Runtime.CreatePod.
type PodSpec struct {
	SandboxID                  string
	CreationID                 string
	Network                    string
	GatewayClusterIP           string
	TemplateImage              string
	DaemonImage                string
	UID                        int64
	GID                        int64
	DeadlineAt                 time.Time
	IdleTimeoutSeconds         int
	CPURequestMillis           int64
	CPULimitMillis             int64
	MemoryRequestMiB           int64
	MemoryLimitMiB             int64
	EphemeralStorageRequestMiB int64
	EphemeralStorageLimitMiB   int64
	WorkVolumeMiB              int64
	DaemonStateMiB             int64
	TemplateEnv                map[string]string
}

// CreateResult reports the classified outcome of creating a Secret or Pod.
type CreateResult struct {
	Name    string
	UID     string
	Outcome string
	Err     error
}

// ObservedSecret reports ownership-checked observation of a sandbox Secret.
type ObservedSecret struct {
	Exists     bool
	Name       string
	UID        string
	Owned      bool
	CreationID string
}

// ObservedPod reports ownership-checked observation of a sandbox Pod.
type ObservedPod struct {
	Exists              bool
	Name                string
	UID                 string
	IP                  string
	Phase               string
	Deleting            bool
	PodReason           string
	ContainerTerminated bool
	ExitCode            int32
	TerminationReason   string
	FinishedAt          time.Time
	Owned               bool
	CreationID          string
}

// DeleteResult reports UID-preconditioned deletion results.
type DeleteResult struct {
	Outcome     string
	Gone        bool
	UIDMismatch bool
	Err         error
}

// ReadyExpectation holds the exact A2/B1 readiness handshake expectations.
type ReadyExpectation struct {
	SandboxID          string
	PodUID             string
	Network            string
	DeadlineAt         time.Time
	IdleTimeoutSeconds int
}

// UploadStreamRequest carries validated upload stream parameters from sandbox domain to Runtime.
type UploadStreamRequest struct {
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

// ExportStream holds verified streaming export headers and body from the daemon.
type ExportStream struct {
	ContentType  string
	ExportFormat string
	Source       string
	Body         io.ReadCloser
}

// Runtime is the consumer-defined narrow Kubernetes + daemon execution port.
type Runtime interface {
	CreateSecret(ctx context.Context, sandboxID, creationID string, deadlineAt time.Time, gatewayToken string) CreateResult
	ReadSecretGatewayToken(ctx context.Context, sandboxID, expectedSecretUID, expectedCreationID, expectedTokenSHA256 string) (string, error)
	CreatePod(ctx context.Context, spec PodSpec) CreateResult
	GetSecret(ctx context.Context, sandboxID string) (ObservedSecret, error)
	GetSecretForCleanup(ctx context.Context, sandboxID string) (ObservedSecret, error)
	GetPod(ctx context.Context, sandboxID string) (ObservedPod, error)
	GetPodForCleanup(ctx context.Context, sandboxID string) (ObservedPod, error)
	DeletePod(ctx context.Context, sandboxID, expectedUID string) DeleteResult
	DeleteSecret(ctx context.Context, sandboxID, expectedUID string) DeleteResult

	VerifyReady(ctx context.Context, exp ReadyExpectation) (daemonv1.ReadyResponse, error)
	GetDaemonStatus(ctx context.Context, sandboxID, expectedPodUID string) (daemonv1.StatusResponse, error)
	IdleFence(ctx context.Context, sandboxID, expectedPodUID string) (daemonv1.IdleFenceResponse, error)
	StopDaemon(ctx context.Context, sandboxID, expectedPodUID string, req daemonv1.StopRequest) (daemonv1.StopResponse, error)

	// A4 daemon upload & export operations.
	StreamUpload(ctx context.Context, req UploadStreamRequest) (daemonv1.UploadState, int, error)
	GetUpload(ctx context.Context, sandboxID, expectedPodUID, uploadKey string, useCleanupBudget bool) (daemonv1.UploadState, error)
	FenceUploadAbsent(ctx context.Context, sandboxID, expectedPodUID, uploadKey string, useCleanupBudget bool) (daemonv1.UploadFenceAbsentResponse, error)
	StreamExport(ctx context.Context, sandboxID, expectedPodUID string, req []byte, maxDuration, idleTimeout time.Duration) (*ExportStream, error)
	StreamFile(ctx context.Context, sandboxID, expectedPodUID, path string, maxDuration, idleTimeout time.Duration) (*FileStream, error)

	// A5/B1 daemon exec operations.
	SubmitExec(ctx context.Context, sandboxID, expectedPodUID string, req daemonv1.ExecRequest, gwCreds *GatewayExecCredentials) (daemonv1.ExecState, int, error)
	ListExecs(ctx context.Context, sandboxID, expectedPodUID string, useCleanupBudget bool) ([]daemonv1.ExecState, error)
	GetExec(ctx context.Context, sandboxID, expectedPodUID, execID string, waitMs int, useCleanupBudget bool) (daemonv1.ExecState, error)
	FenceExecAbsent(ctx context.Context, sandboxID, expectedPodUID, execID string, useCleanupBudget bool) (daemonv1.ExecFenceAbsentResponse, error)
	KillExec(ctx context.Context, sandboxID, expectedPodUID, execID string, graceSec int) (daemonv1.ExecState, int, error)
	ReadExecLogs(ctx context.Context, sandboxID, expectedPodUID, execID, stream string, offset, maxBytes int64) (ExecLogSlice, error)
}
