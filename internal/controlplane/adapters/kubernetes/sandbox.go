package k8s

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const (
	sandboxProvisionQPS   float32 = 10
	sandboxProvisionBurst         = 20
	sandboxCleanupQPS     float32 = 15
	sandboxCleanupBurst           = 30
	sandboxK8sTimeout             = 15 * time.Second
)

// Mark only Sandbox K8s mutations: client-go retries Retry-After even for
// Create/Delete, and net/http follows 3xx redirects by default.
type sandboxMutationRequest struct{}

var errSandboxMutationRedirect = errors.New("sandbox kubernetes mutation redirect refused")

type sandboxMutationTransport struct{ base http.RoundTripper }

func (t sandboxMutationTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := t.base.RoundTrip(r)
	if err != nil || r.Context().Value(sandboxMutationRequest{}) != true {
		return response, err
	}
	response.Header.Del("Retry-After")
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		_ = response.Body.Close()
		return nil, errSandboxMutationRedirect
	}
	return response, nil
}

func sandboxMutationContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, sandboxMutationRequest{}, true)
}

// SandboxOpOutcome classifies external K8s mutations per #576 / #578.
// AlreadyExists is distinct from Rejected because an object with the stable name
// already exists and must be inspected for ownership/UID rather than treated as absent.
type SandboxOpOutcome string

const (
	OutcomeNeverStarted  SandboxOpOutcome = "never_started"
	OutcomeAlreadyExists SandboxOpOutcome = "already_exists"
	OutcomeRejected      SandboxOpOutcome = "rejected"
	OutcomeSucceeded     SandboxOpOutcome = "succeeded"
	OutcomeUnknown       SandboxOpOutcome = "unknown"
)

// SandboxPodPhase is a project-owned Pod phase enum (no k8s.io types leaked to callers).
type SandboxPodPhase string

const (
	PodPhasePending   SandboxPodPhase = "Pending"
	PodPhaseRunning   SandboxPodPhase = "Running"
	PodPhaseSucceeded SandboxPodPhase = "Succeeded"
	PodPhaseFailed    SandboxPodPhase = "Failed"
	PodPhaseUnknown   SandboxPodPhase = "Unknown"
)

// SandboxAdapter owns A2's Kubernetes operations, independent provision vs cleanup
// rate-limited clientsets, per-instance mTLS issuance, and CP -> daemon client.
type SandboxAdapter struct {
	// provisionClient handles creation, normal readiness/status observation, and
	// CP-namespace TLS Secret reads (never borrowing resident lifecycle quota).
	provisionClient kubernetes.Interface
	// cleanupClient handles deletion and cleanup-path observation/reclaim checks
	// so heavy provisioning or readiness polling cannot starve reclamation.
	cleanupClient  kubernetes.Interface
	cpNamespace    string
	execNamespace  string
	requestTimeout time.Duration

	mu    sync.RWMutex
	trust *sandboxTrust
	nowFn func() time.Time

	// daemonPortOverride is test-only (0 uses daemonv1.ListenPort = 4701).
	daemonPortOverride int
}

// NewSandboxAdapter reuses Client's authenticated HTTP transport to create two
// independent, bounded-timeout clientsets for Sandbox provisioning/reads vs cleanup.
// Resident Clients that never enable Sandbox allocate zero extra clientsets.
func (c *Client) NewSandboxAdapter(execNamespace string) (*SandboxAdapter, error) {
	if c == nil || c.restCfg == nil || c.httpClient == nil {
		return nil, errors.New("sandbox adapter requires a production k8s.Client constructed via NewClient")
	}
	baseTransport := c.httpClient.Transport
	if baseTransport == nil {
		baseTransport = http.DefaultTransport
	}
	sandboxHTTP := &http.Client{
		Transport:     sandboxMutationTransport{base: baseTransport},
		CheckRedirect: c.httpClient.CheckRedirect,
		Jar:           c.httpClient.Jar,
		Timeout:       c.httpClient.Timeout,
	}

	provisionCfg := rest.CopyConfig(c.restCfg)
	provisionCfg.QPS = sandboxProvisionQPS
	provisionCfg.Burst = sandboxProvisionBurst
	provisionCfg.Timeout = sandboxK8sTimeout
	provisionCS, err := kubernetes.NewForConfigAndClient(provisionCfg, sandboxHTTP)
	if err != nil {
		return nil, fmt.Errorf("build sandbox provision clientset: %w", err)
	}

	cleanupCfg := rest.CopyConfig(c.restCfg)
	cleanupCfg.QPS = sandboxCleanupQPS
	cleanupCfg.Burst = sandboxCleanupBurst
	cleanupCfg.Timeout = sandboxK8sTimeout
	cleanupCS, err := kubernetes.NewForConfigAndClient(cleanupCfg, sandboxHTTP)
	if err != nil {
		return nil, fmt.Errorf("build sandbox cleanup clientset: %w", err)
	}

	return newSandboxAdapter(provisionCS, cleanupCS, c.namespace, execNamespace)
}

func newSandboxAdapter(provisionClient, cleanupClient kubernetes.Interface, cpNamespace, execNamespace string) (*SandboxAdapter, error) {
	if provisionClient == nil || cleanupClient == nil {
		return nil, errors.New("sandbox adapter requires non-nil provision and cleanup clientsets")
	}
	if cpNamespace == "" || execNamespace == "" {
		return nil, errors.New("cpNamespace and execNamespace are required")
	}
	if cpNamespace == execNamespace {
		return nil, errors.New("sandbox execution namespace must be isolated from CP namespace")
	}
	return &SandboxAdapter{
		provisionClient: provisionClient,
		cleanupClient:   cleanupClient,
		cpNamespace:     cpNamespace,
		execNamespace:   execNamespace,
		requestTimeout:  sandboxK8sTimeout,
		nowFn:           time.Now,
	}, nil
}

func (a *SandboxAdapter) now() time.Time {
	if a.nowFn != nil {
		return a.nowFn().UTC()
	}
	return time.Now().UTC()
}

// withRequestTimeout always caps each K8s call at a.requestTimeout even when the
// caller passes a context with a much longer deadline.
func (a *SandboxAdapter) withRequestTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, a.requestTimeout)
}

// ObjectCreateResult reports the outcome of creating a single Secret or Pod.
type ObjectCreateResult struct {
	Name    string
	UID     string
	Outcome SandboxOpOutcome
	Err     error
}

// ObservedSecret reports ownership-checked observation of a sandbox instance Secret.
type ObservedSecret struct {
	Exists     bool
	Name       string
	UID        string
	Owned      bool
	CreationID string
}

// ObservedPod reports ownership-checked observation of a sandbox Pod without leaking k8s.io types.
type ObservedPod struct {
	Exists              bool
	Name                string
	UID                 string
	IP                  string
	Phase               SandboxPodPhase
	Deleting            bool
	PodReason           string
	ContainerTerminated bool
	ExitCode            int32
	TerminationReason   string
	FinishedAt          time.Time
	Owned               bool
	CreationID          string
}

// DeleteResult distinguishes delete requested (Gone=false) from confirmed absent (Gone=true),
// and surfaces UID precondition mismatches without deleting a substitute object.
type DeleteResult struct {
	Outcome     SandboxOpOutcome
	Gone        bool
	UIDMismatch bool
	Err         error
}

// CreateSandboxSecret issues a fresh per-sandbox TLS leaf and creates the Pod Secret
// using the dedicated provision clientset.
func (a *SandboxAdapter) CreateSandboxSecret(ctx context.Context, sandboxID string, deadlineAt time.Time) ObjectCreateResult {
	return a.createSandboxSecret(ctx, sandboxID, "", deadlineAt, "")
}

// CreateSandboxSecretWithCreationID creates the per-sandbox TLS Secret carrying a
// persisted creation token label so crash recovery can prove ownership before UID is saved.
func (a *SandboxAdapter) CreateSandboxSecretWithCreationID(ctx context.Context, sandboxID, creationID string, deadlineAt time.Time) ObjectCreateResult {
	if !IsValidSandboxCreationID(creationID) {
		return ObjectCreateResult{Name: SandboxSecretName(sandboxID), Outcome: OutcomeNeverStarted, Err: errors.New("invalid sandbox creationId")}
	}
	return a.createSandboxSecret(ctx, sandboxID, creationID, deadlineAt, "")
}

// CreateSandboxSecretWithGatewayToken creates the per-sandbox Secret with TLS material
// and (when gatewayToken is non-empty) stores the instance gateway token under an
// unprojected Secret key (never mounted into /run/ap-tls/).
func (a *SandboxAdapter) CreateSandboxSecretWithGatewayToken(ctx context.Context, sandboxID, creationID string, deadlineAt time.Time, gatewayToken string) ObjectCreateResult {
	if !IsValidSandboxCreationID(creationID) {
		return ObjectCreateResult{Name: SandboxSecretName(sandboxID), Outcome: OutcomeNeverStarted, Err: errors.New("invalid sandbox creationId")}
	}
	if gatewayToken != "" {
		if !utf8.ValidString(gatewayToken) || strings.TrimSpace(gatewayToken) != gatewayToken || strings.ContainsAny(gatewayToken, " \t\r\n\x00") {
			return ObjectCreateResult{Name: SandboxSecretName(sandboxID), Outcome: OutcomeNeverStarted, Err: errors.New("invalid sandbox gateway token")}
		}
	}
	return a.createSandboxSecret(ctx, sandboxID, creationID, deadlineAt, gatewayToken)
}

func (a *SandboxAdapter) createSandboxSecret(ctx context.Context, sandboxID, creationID string, deadlineAt time.Time, gatewayToken string) ObjectCreateResult {
	name := SandboxSecretName(sandboxID)
	if !daemonv1.IsValidSandboxID(sandboxID) {
		return ObjectCreateResult{Name: name, Outcome: OutcomeNeverStarted, Err: errors.New("invalid sandboxId")}
	}
	a.mu.RLock()
	trust := a.trust
	a.mu.RUnlock()
	if trust == nil {
		return ObjectCreateResult{Name: name, Outcome: OutcomeNeverStarted, Err: errors.New("sandbox TLS trust not configured")}
	}
	data, err := trust.issueInstanceSecretData(sandboxID, deadlineAt, a.now())
	if err != nil {
		return ObjectCreateResult{Name: name, Outcome: OutcomeNeverStarted, Err: err}
	}
	if gatewayToken != "" {
		data[SandboxGatewayTokenSecretKey] = []byte(gatewayToken)
	}
	labels := SandboxOwnershipLabels(sandboxID)
	if creationID != "" {
		labels[LabelSandboxCreationID] = creationID
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: a.execNamespace,
			Labels:    labels,
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}
	callCtx, cancel := a.withRequestTimeout(ctx)
	defer cancel()
	created, err := a.provisionClient.CoreV1().Secrets(a.execNamespace).Create(sandboxMutationContext(callCtx), sec, metav1.CreateOptions{})
	if err != nil {
		return ObjectCreateResult{Name: name, Outcome: classifyCreateError(err), Err: fmt.Errorf("create sandbox Secret: %w", err)}
	}
	return ObjectCreateResult{Name: created.Name, UID: string(created.UID), Outcome: OutcomeSucceeded}
}

// ReadSandboxGatewayToken reads the unprojected gateway-token key from the original
// instance Secret ONLY after verifying exact Secret UID, ownership labels, creationID,
// and SHA-256 digest match. Never includes the token value in errors.
func (a *SandboxAdapter) ReadSandboxGatewayToken(ctx context.Context, sandboxID, expectedSecretUID, expectedCreationID, expectedTokenSHA256 string) (string, error) {
	if !daemonv1.IsValidSandboxID(sandboxID) || expectedSecretUID == "" || !IsValidSandboxCreationID(expectedCreationID) || !daemonv1.IsValidSHA256Hex(expectedTokenSHA256) {
		return "", fmt.Errorf("%w: invalid gateway Secret verification parameters", ErrSandboxSecretInvalid)
	}
	name := SandboxSecretName(sandboxID)
	callCtx, cancel := a.withRequestTimeout(ctx)
	defer cancel()
	sec, err := a.provisionClient.CoreV1().Secrets(a.execNamespace).Get(callCtx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", fmt.Errorf("%w: Secret not found", ErrSandboxSecretInvalid)
	}
	if err != nil {
		return "", fmt.Errorf("get sandbox Secret for gateway token: %w", err)
	}
	if string(sec.UID) != expectedSecretUID ||
		!sandboxLabelsMatch(sec.Labels, SandboxOwnershipLabels(sandboxID)) ||
		sec.Labels[LabelSandboxCreationID] != expectedCreationID {
		return "", fmt.Errorf("%w: Secret UID, ownership labels, or creation-id mismatch", ErrSandboxSecretInvalid)
	}
	raw, ok := sec.Data[SandboxGatewayTokenSecretKey]
	if !ok || len(raw) == 0 {
		return "", fmt.Errorf("%w: Secret missing gateway token key", ErrSandboxSecretInvalid)
	}
	tok := string(raw)
	if !utf8.ValidString(tok) || strings.TrimSpace(tok) != tok || strings.ContainsAny(tok, " \t\r\n\x00") {
		return "", fmt.Errorf("%w: Secret gateway token format invalid", ErrSandboxSecretInvalid)
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != expectedTokenSHA256 {
		return "", fmt.Errorf("%w: Secret gateway token digest mismatch", ErrSandboxSecretInvalid)
	}
	return tok, nil
}

// CreateSandboxPod renders and creates the Pod using the dedicated provision clientset.
func (a *SandboxAdapter) CreateSandboxPod(ctx context.Context, spec SandboxPodSpec) ObjectCreateResult {
	name := SandboxPodName(spec.SandboxID)
	pod, err := renderSandboxPod(a.execNamespace, spec, a.now())
	if err != nil {
		return ObjectCreateResult{Name: name, Outcome: OutcomeNeverStarted, Err: err}
	}
	callCtx, cancel := a.withRequestTimeout(ctx)
	defer cancel()
	created, err := a.provisionClient.CoreV1().Pods(a.execNamespace).Create(sandboxMutationContext(callCtx), pod, metav1.CreateOptions{})
	if err != nil {
		return ObjectCreateResult{Name: name, Outcome: classifyCreateError(err), Err: fmt.Errorf("create sandbox Pod: %w", err)}
	}
	return ObjectCreateResult{Name: created.Name, UID: string(created.UID), Outcome: OutcomeSucceeded}
}

// GetSandboxSecret reads and verifies ownership of the instance Secret using the provision budget.
func (a *SandboxAdapter) GetSandboxSecret(ctx context.Context, sandboxID string) (ObservedSecret, error) {
	return a.getSandboxSecret(ctx, a.provisionClient, sandboxID)
}

// GetSandboxSecretForCleanup reads and verifies ownership of the instance Secret using the cleanup budget.
func (a *SandboxAdapter) GetSandboxSecretForCleanup(ctx context.Context, sandboxID string) (ObservedSecret, error) {
	return a.getSandboxSecret(ctx, a.cleanupClient, sandboxID)
}

func (a *SandboxAdapter) getSandboxSecret(ctx context.Context, cs kubernetes.Interface, sandboxID string) (ObservedSecret, error) {
	if !daemonv1.IsValidSandboxID(sandboxID) {
		return ObservedSecret{}, errors.New("invalid sandboxId")
	}
	name := SandboxSecretName(sandboxID)
	callCtx, cancel := a.withRequestTimeout(ctx)
	defer cancel()
	sec, err := cs.CoreV1().Secrets(a.execNamespace).Get(callCtx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ObservedSecret{Exists: false, Name: name}, nil
	}
	if err != nil {
		return ObservedSecret{}, fmt.Errorf("get sandbox Secret: %w", err)
	}
	return ObservedSecret{
		Exists:     true,
		Name:       sec.Name,
		UID:        string(sec.UID),
		Owned:      sandboxLabelsMatch(sec.Labels, SandboxOwnershipLabels(sandboxID)),
		CreationID: sec.Labels[LabelSandboxCreationID],
	}, nil
}

// GetSandboxPod reads current K8s Pod UID, IP, phase, deletion/termination state, and
// ownership using the normal provision/observation budget.
func (a *SandboxAdapter) GetSandboxPod(ctx context.Context, sandboxID string) (ObservedPod, error) {
	return a.getSandboxPod(ctx, a.provisionClient, sandboxID)
}

// GetSandboxPodForCleanup reads current K8s Pod state using the isolated cleanup budget.
func (a *SandboxAdapter) GetSandboxPodForCleanup(ctx context.Context, sandboxID string) (ObservedPod, error) {
	return a.getSandboxPod(ctx, a.cleanupClient, sandboxID)
}

func (a *SandboxAdapter) getSandboxPod(ctx context.Context, cs kubernetes.Interface, sandboxID string) (ObservedPod, error) {
	if !daemonv1.IsValidSandboxID(sandboxID) {
		return ObservedPod{}, errors.New("invalid sandboxId")
	}
	name := SandboxPodName(sandboxID)
	callCtx, cancel := a.withRequestTimeout(ctx)
	defer cancel()
	pod, err := cs.CoreV1().Pods(a.execNamespace).Get(callCtx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ObservedPod{Exists: false, Name: name}, nil
	}
	if err != nil {
		return ObservedPod{}, fmt.Errorf("get sandbox Pod: %w", err)
	}
	obs := ObservedPod{
		Exists:     true,
		Name:       pod.Name,
		UID:        string(pod.UID),
		IP:         pod.Status.PodIP,
		Phase:      SandboxPodPhase(pod.Status.Phase),
		Deleting:   pod.DeletionTimestamp != nil,
		PodReason:  pod.Status.Reason,
		Owned:      sandboxLabelsMatch(pod.Labels, SandboxOwnershipLabels(sandboxID)),
		CreationID: pod.Labels[LabelSandboxCreationID],
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == "sandbox" && cs.State.Terminated != nil {
			obs.ContainerTerminated = true
			obs.ExitCode = cs.State.Terminated.ExitCode
			obs.TerminationReason = cs.State.Terminated.Reason
			obs.FinishedAt = cs.State.Terminated.FinishedAt.Time.UTC()
			break
		}
	}
	return obs, nil
}

// DeleteSandboxPod deletes only the exact Pod matching expectedUID via Preconditions.UID
// using the isolated cleanup budget. Accepted delete (Gone=false) != confirmed gone (Gone=true).
func (a *SandboxAdapter) DeleteSandboxPod(ctx context.Context, sandboxID, expectedUID string) DeleteResult {
	if !daemonv1.IsValidSandboxID(sandboxID) || expectedUID == "" {
		return DeleteResult{Outcome: OutcomeNeverStarted, Err: errors.New("valid sandboxId and expectedUID are required")}
	}
	obs, err := a.GetSandboxPodForCleanup(ctx, sandboxID)
	if err != nil {
		return DeleteResult{Outcome: OutcomeUnknown, Err: err}
	}
	if !obs.Exists {
		return DeleteResult{Outcome: OutcomeSucceeded, Gone: true}
	}
	if !obs.Owned || obs.UID != expectedUID {
		return DeleteResult{
			Outcome:     OutcomeRejected,
			UIDMismatch: true,
			Err:         fmt.Errorf("refusing to delete sandbox Pod %s: ownership or UID mismatch", obs.Name),
		}
	}
	uid := types.UID(expectedUID)
	callCtx, cancel := a.withRequestTimeout(ctx)
	defer cancel()
	err = a.cleanupClient.CoreV1().Pods(a.execNamespace).Delete(sandboxMutationContext(callCtx), obs.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid},
	})
	return classifyDeleteResult("Pod", err)
}

// DeleteSandboxSecret deletes only the exact Secret matching expectedUID via Preconditions.UID
// using the isolated cleanup budget.
func (a *SandboxAdapter) DeleteSandboxSecret(ctx context.Context, sandboxID, expectedUID string) DeleteResult {
	if !daemonv1.IsValidSandboxID(sandboxID) || expectedUID == "" {
		return DeleteResult{Outcome: OutcomeNeverStarted, Err: errors.New("valid sandboxId and expectedUID are required")}
	}
	obs, err := a.GetSandboxSecretForCleanup(ctx, sandboxID)
	if err != nil {
		return DeleteResult{Outcome: OutcomeUnknown, Err: err}
	}
	if !obs.Exists {
		return DeleteResult{Outcome: OutcomeSucceeded, Gone: true}
	}
	if !obs.Owned || obs.UID != expectedUID {
		return DeleteResult{
			Outcome:     OutcomeRejected,
			UIDMismatch: true,
			Err:         fmt.Errorf("refusing to delete sandbox Secret %s: ownership or UID mismatch", obs.Name),
		}
	}
	uid := types.UID(expectedUID)
	callCtx, cancel := a.withRequestTimeout(ctx)
	defer cancel()
	err = a.cleanupClient.CoreV1().Secrets(a.execNamespace).Delete(sandboxMutationContext(callCtx), obs.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid},
	})
	return classifyDeleteResult("Secret", err)
}

func sandboxLabelsMatch(got, want map[string]string) bool {
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}

func classifyCreateError(err error) SandboxOpOutcome {
	if apierrors.IsAlreadyExists(err) {
		return OutcomeAlreadyExists
	}
	if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) || apierrors.IsBadRequest(err) || apierrors.IsUnauthorized(err) {
		return OutcomeRejected
	}
	var statusErr *apierrors.StatusError
	if errors.As(err, &statusErr) {
		code := int(statusErr.ErrStatus.Code)
		if code >= http.StatusBadRequest && code < http.StatusInternalServerError && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests {
			return OutcomeRejected
		}
	}
	return OutcomeUnknown
}

func classifyDeleteResult(what string, err error) DeleteResult {
	if err == nil {
		return DeleteResult{Outcome: OutcomeSucceeded, Gone: false}
	}
	if apierrors.IsNotFound(err) {
		return DeleteResult{Outcome: OutcomeSucceeded, Gone: true}
	}
	if apierrors.IsConflict(err) {
		return DeleteResult{
			Outcome:     OutcomeRejected,
			UIDMismatch: true,
			Err:         fmt.Errorf("delete sandbox %s UID precondition conflict: %w", what, err),
		}
	}
	if apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) {
		return DeleteResult{Outcome: OutcomeRejected, Err: fmt.Errorf("delete sandbox %s rejected: %w", what, err)}
	}
	return DeleteResult{Outcome: OutcomeUnknown, Err: fmt.Errorf("delete sandbox %s outcome unknown: %w", what, err)}
}
