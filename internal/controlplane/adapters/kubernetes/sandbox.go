package k8s

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const (
	defaultSandboxCreateQPS     float32 = 10
	defaultSandboxCreateBurst           = 20
	defaultSandboxCleanupQPS    float32 = 15
	defaultSandboxCleanupBurst          = 30
	defaultSandboxK8sTimeout            = 15 * time.Second
)

// SandboxOpOutcome classifies external K8s mutations per #576 / #578 so A3 never
// treats an ambiguous timeout, 5xx, or AlreadyExists as permission to recreate.
type SandboxOpOutcome string

const (
	OutcomeNeverStarted SandboxOpOutcome = "never_started"
	OutcomeRejected     SandboxOpOutcome = "rejected"
	OutcomeSucceeded    SandboxOpOutcome = "succeeded"
	OutcomeUnknown      SandboxOpOutcome = "unknown"
)

// SandboxLimiterConfig configures independent QPS/Burst/Timeout budgets for
// Sandbox creation vs cleanup/observation clientsets (never sharing resident Client limiters).
type SandboxLimiterConfig struct {
	CreateQPS      float32
	CreateBurst    int
	CleanupQPS     float32
	CleanupBurst   int
	RequestTimeout time.Duration
}

// SandboxAdapter owns A2's Kubernetes operations, independent creation/cleanup
// rate limiters, per-instance mTLS issuance, and CP -> daemon authenticated client.
type SandboxAdapter struct {
	cpSecretsClient kubernetes.Interface
	createClient    kubernetes.Interface
	cleanupClient   kubernetes.Interface
	cpNamespace     string
	execNamespace   string
	requestTimeout  time.Duration

	mu    sync.RWMutex
	trust *sandboxTrust
	nowFn func() time.Time

	// daemonPortOverride is test-only (0 means standard daemonv1.ListenPort = 4701).
	daemonPortOverride int
}

// NewSandboxAdapter constructs a SandboxAdapter reusing the authenticated HTTP
// transport from Client while creating two dedicated, independently rate-limited
// clientsets for creation vs cleanup/observation. Ordinary resident Clients that
// never call NewSandboxAdapter allocate zero extra clientsets.
func (c *Client) NewSandboxAdapter(execNamespace string, cfg SandboxLimiterConfig) (*SandboxAdapter, error) {
	if c == nil || c.restCfg == nil || c.httpClient == nil {
		return nil, errors.New("sandbox adapter requires a production k8s.Client constructed via NewClient")
	}
	if execNamespace == "" {
		return nil, errors.New("sandbox execution namespace is required")
	}
	if execNamespace == c.namespace {
		return nil, errors.New("sandbox execution namespace must be isolated from CP namespace")
	}
	if cfg.CreateQPS <= 0 {
		cfg.CreateQPS = defaultSandboxCreateQPS
	}
	if cfg.CreateBurst <= 0 {
		cfg.CreateBurst = defaultSandboxCreateBurst
	}
	if cfg.CleanupQPS <= 0 {
		cfg.CleanupQPS = defaultSandboxCleanupQPS
	}
	if cfg.CleanupBurst <= 0 {
		cfg.CleanupBurst = defaultSandboxCleanupBurst
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = defaultSandboxK8sTimeout
	}

	createCfg := rest.CopyConfig(c.restCfg)
	createCfg.QPS = cfg.CreateQPS
	createCfg.Burst = cfg.CreateBurst
	createCfg.Timeout = cfg.RequestTimeout
	createCS, err := kubernetes.NewForConfigAndClient(createCfg, c.httpClient)
	if err != nil {
		return nil, fmt.Errorf("build sandbox create clientset: %w", err)
	}

	cleanupCfg := rest.CopyConfig(c.restCfg)
	cleanupCfg.QPS = cfg.CleanupQPS
	cleanupCfg.Burst = cfg.CleanupBurst
	cleanupCfg.Timeout = cfg.RequestTimeout
	cleanupCS, err := kubernetes.NewForConfigAndClient(cleanupCfg, c.httpClient)
	if err != nil {
		return nil, fmt.Errorf("build sandbox cleanup clientset: %w", err)
	}

	return &SandboxAdapter{
		cpSecretsClient: c.clientset,
		createClient:    createCS,
		cleanupClient:   cleanupCS,
		cpNamespace:     c.namespace,
		execNamespace:   execNamespace,
		requestTimeout:  cfg.RequestTimeout,
		nowFn:           time.Now,
	}, nil
}

// NewSandboxAdapterWithClientsets injects separate clientsets (for official fake tests).
func NewSandboxAdapterWithClientsets(cpSecretsClient, createClient, cleanupClient kubernetes.Interface, cpNamespace, execNamespace string) (*SandboxAdapter, error) {
	if cpSecretsClient == nil || createClient == nil || cleanupClient == nil {
		return nil, errors.New("sandbox adapter requires non-nil cpSecrets, create, and cleanup clientsets")
	}
	if cpNamespace == "" || execNamespace == "" {
		return nil, errors.New("cpNamespace and execNamespace are required")
	}
	if cpNamespace == execNamespace {
		return nil, errors.New("sandbox execution namespace must be isolated from CP namespace")
	}
	return &SandboxAdapter{
		cpSecretsClient: cpSecretsClient,
		createClient:    createClient,
		cleanupClient:   cleanupClient,
		cpNamespace:     cpNamespace,
		execNamespace:   execNamespace,
		requestTimeout:  defaultSandboxK8sTimeout,
		nowFn:           time.Now,
	}, nil
}

func (a *SandboxAdapter) now() time.Time {
	if a.nowFn != nil {
		return a.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (a *SandboxAdapter) withRequestTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, a.requestTimeout)
}

// ObjectCreateResult reports the outcome of creating a single Secret or Pod.
type ObjectCreateResult struct {
	Name          string
	UID           string
	Outcome       SandboxOpOutcome
	AlreadyExists bool
	Err           error
}

// ObservedSecret reports ownership-checked observation of a sandbox instance Secret.
type ObservedSecret struct {
	Exists bool
	Name   string
	UID    string
	Owned  bool
}

// ObservedPod reports ownership-checked observation of a sandbox Pod.
type ObservedPod struct {
	Exists              bool
	Name                string
	UID                 string
	IP                  string
	Phase               corev1.PodPhase
	PodReason           string
	ContainerTerminated bool
	ExitCode            int32
	TerminationReason   string
	FinishedAt          time.Time
	Owned               bool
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
// in the execution namespace using the dedicated creation clientset.
func (a *SandboxAdapter) CreateSandboxSecret(ctx context.Context, sandboxID string, deadlineAt time.Time) ObjectCreateResult {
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
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: a.execNamespace,
			Labels:    SandboxOwnershipLabels(sandboxID),
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}
	callCtx, cancel := a.withRequestTimeout(ctx)
	defer cancel()
	created, err := a.createClient.CoreV1().Secrets(a.execNamespace).Create(callCtx, sec, metav1.CreateOptions{})
	if err != nil {
		outcome, already := classifyCreateError(err)
		return ObjectCreateResult{Name: name, Outcome: outcome, AlreadyExists: already, Err: fmt.Errorf("create sandbox Secret: %w", err)}
	}
	return ObjectCreateResult{
		Name:    created.Name,
		UID:     string(created.UID),
		Outcome: OutcomeSucceeded,
	}
}

// CreateSandboxPod renders and creates the Pod in the execution namespace using
// the dedicated creation clientset.
func (a *SandboxAdapter) CreateSandboxPod(ctx context.Context, spec SandboxPodSpec) ObjectCreateResult {
	name := SandboxPodName(spec.SandboxID)
	pod, err := RenderSandboxPod(a.execNamespace, spec, a.now())
	if err != nil {
		return ObjectCreateResult{Name: name, Outcome: OutcomeNeverStarted, Err: err}
	}
	callCtx, cancel := a.withRequestTimeout(ctx)
	defer cancel()
	created, err := a.createClient.CoreV1().Pods(a.execNamespace).Create(callCtx, pod, metav1.CreateOptions{})
	if err != nil {
		outcome, already := classifyCreateError(err)
		return ObjectCreateResult{Name: name, Outcome: outcome, AlreadyExists: already, Err: fmt.Errorf("create sandbox Pod: %w", err)}
	}
	return ObjectCreateResult{
		Name:    created.Name,
		UID:     string(created.UID),
		Outcome: OutcomeSucceeded,
	}
}

// GetSandboxSecret reads and verifies ownership labels of the instance TLS Secret
// using the dedicated cleanup/observation clientset.
func (a *SandboxAdapter) GetSandboxSecret(ctx context.Context, sandboxID string) (ObservedSecret, error) {
	if !daemonv1.IsValidSandboxID(sandboxID) {
		return ObservedSecret{}, errors.New("invalid sandboxId")
	}
	name := SandboxSecretName(sandboxID)
	callCtx, cancel := a.withRequestTimeout(ctx)
	defer cancel()
	sec, err := a.cleanupClient.CoreV1().Secrets(a.execNamespace).Get(callCtx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ObservedSecret{Exists: false, Name: name}, nil
	}
	if err != nil {
		return ObservedSecret{}, fmt.Errorf("get sandbox Secret: %w", err)
	}
	return ObservedSecret{
		Exists: true,
		Name:   sec.Name,
		UID:    string(sec.UID),
		Owned:  sandboxLabelsMatch(sec.Labels, SandboxOwnershipLabels(sandboxID)),
	}, nil
}

// GetSandboxPod reads the current K8s Pod UID, IP, phase, termination status, and
// verifies ownership labels using the dedicated cleanup/observation clientset.
func (a *SandboxAdapter) GetSandboxPod(ctx context.Context, sandboxID string) (ObservedPod, error) {
	if !daemonv1.IsValidSandboxID(sandboxID) {
		return ObservedPod{}, errors.New("invalid sandboxId")
	}
	name := SandboxPodName(sandboxID)
	callCtx, cancel := a.withRequestTimeout(ctx)
	defer cancel()
	pod, err := a.cleanupClient.CoreV1().Pods(a.execNamespace).Get(callCtx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ObservedPod{Exists: false, Name: name}, nil
	}
	if err != nil {
		return ObservedPod{}, fmt.Errorf("get sandbox Pod: %w", err)
	}
	obs := ObservedPod{
		Exists:    true,
		Name:      pod.Name,
		UID:       string(pod.UID),
		IP:        pod.Status.PodIP,
		Phase:     pod.Status.Phase,
		PodReason: pod.Status.Reason,
		Owned:     sandboxLabelsMatch(pod.Labels, SandboxOwnershipLabels(sandboxID)),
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

// DeleteSandboxPod deletes only the exact Pod matching expectedUID via K8s
// Preconditions.UID, using the dedicated cleanup clientset.
// Delete accepted (Gone=false) is explicitly distinct from confirmed absent (Gone=true).
func (a *SandboxAdapter) DeleteSandboxPod(ctx context.Context, sandboxID, expectedUID string) DeleteResult {
	if !daemonv1.IsValidSandboxID(sandboxID) || expectedUID == "" {
		return DeleteResult{Outcome: OutcomeNeverStarted, Err: errors.New("valid sandboxId and expectedUID are required")}
	}
	obs, err := a.GetSandboxPod(ctx, sandboxID)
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
	err = a.cleanupClient.CoreV1().Pods(a.execNamespace).Delete(callCtx, obs.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid},
	})
	return classifyDeleteResult("Pod", err)
}

// DeleteSandboxSecret deletes only the exact Secret matching expectedUID via K8s
// Preconditions.UID, using the dedicated cleanup clientset.
func (a *SandboxAdapter) DeleteSandboxSecret(ctx context.Context, sandboxID, expectedUID string) DeleteResult {
	if !daemonv1.IsValidSandboxID(sandboxID) || expectedUID == "" {
		return DeleteResult{Outcome: OutcomeNeverStarted, Err: errors.New("valid sandboxId and expectedUID are required")}
	}
	obs, err := a.GetSandboxSecret(ctx, sandboxID)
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
	err = a.cleanupClient.CoreV1().Secrets(a.execNamespace).Delete(callCtx, obs.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid},
	})
	return classifyDeleteResult("Secret", err)
}

// WaitPodGone polls GetSandboxPod until the original UID Pod no longer exists
// (either NotFound or replaced by a different UID).
func (a *SandboxAdapter) WaitPodGone(ctx context.Context, sandboxID, expectedUID string, pollInterval time.Duration) error {
	if !daemonv1.IsValidSandboxID(sandboxID) || expectedUID == "" {
		return errors.New("valid sandboxId and expectedUID are required")
	}
	if pollInterval <= 0 {
		pollInterval = 250 * time.Millisecond
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		obs, err := a.GetSandboxPod(ctx, sandboxID)
		if err == nil && (!obs.Exists || obs.UID != expectedUID) {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait sandbox Pod gone: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func sandboxLabelsMatch(got, want map[string]string) bool {
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}

func classifyCreateError(err error) (outcome SandboxOpOutcome, alreadyExists bool) {
	if apierrors.IsAlreadyExists(err) {
		return OutcomeRejected, true
	}
	if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) || apierrors.IsBadRequest(err) || apierrors.IsUnauthorized(err) {
		return OutcomeRejected, false
	}
	var statusErr *apierrors.StatusError
	if errors.As(err, &statusErr) {
		code := int(statusErr.ErrStatus.Code)
		if code >= http.StatusBadRequest && code < http.StatusInternalServerError && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests {
			return OutcomeRejected, false
		}
	}
	return OutcomeUnknown, false
}

func classifyDeleteResult(what string, err error) DeleteResult {
	if err == nil {
		// Delete accepted by apiserver != confirmed vanished from cluster.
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
