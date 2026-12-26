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
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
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

var _ sandbox.Runtime = (*SandboxAdapter)(nil)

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

// NewSandboxAdapterWithClientset wires an injected clientset and local daemon
// listener for integration tests. Production uses Client.NewSandboxAdapter.
func NewSandboxAdapterWithClientset(cs kubernetes.Interface, cpNamespace, execNamespace string, port int) (*SandboxAdapter, error) {
	a, err := newSandboxAdapter(cs, cs, cpNamespace, execNamespace)
	if err != nil {
		return nil, err
	}
	a.daemonPortOverride = port
	return a, nil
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

// CreateSecret creates the per-sandbox Secret with TLS material
// and (when gatewayToken is non-empty) stores the instance gateway token under an
// unprojected Secret key (never mounted into /run/ap-tls/).
func (a *SandboxAdapter) CreateSecret(ctx context.Context, sandboxID, creationID string, deadlineAt time.Time, gatewayToken string) sandbox.CreateResult {
	if !IsValidSandboxCreationID(creationID) {
		return sandbox.CreateResult{Name: SandboxSecretName(sandboxID), Outcome: sandbox.OpNeverStarted, Err: errors.New("invalid sandbox creationId")}
	}
	if gatewayToken != "" {
		if !utf8.ValidString(gatewayToken) || strings.TrimSpace(gatewayToken) != gatewayToken || strings.ContainsAny(gatewayToken, " \t\r\n\x00") {
			return sandbox.CreateResult{Name: SandboxSecretName(sandboxID), Outcome: sandbox.OpNeverStarted, Err: errors.New("invalid sandbox gateway token")}
		}
	}
	name := SandboxSecretName(sandboxID)
	if !daemonv1.IsValidSandboxID(sandboxID) {
		return sandbox.CreateResult{Name: name, Outcome: sandbox.OpNeverStarted, Err: errors.New("invalid sandboxId")}
	}
	a.mu.RLock()
	trust := a.trust
	a.mu.RUnlock()
	if trust == nil {
		return sandbox.CreateResult{Name: name, Outcome: sandbox.OpNeverStarted, Err: errors.New("sandbox TLS trust not configured")}
	}
	data, err := trust.issueInstanceSecretData(sandboxID, deadlineAt, a.now())
	if err != nil {
		return sandbox.CreateResult{Name: name, Outcome: sandbox.OpNeverStarted, Err: err}
	}
	if gatewayToken != "" {
		data[SandboxGatewayTokenSecretKey] = []byte(gatewayToken)
	}
	labels := SandboxOwnershipLabels(sandboxID)
	labels[LabelSandboxCreationID] = creationID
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
		return sandbox.CreateResult{Name: name, Outcome: classifyCreateError(err), Err: fmt.Errorf("create sandbox Secret: %w", err)}
	}
	return sandbox.CreateResult{Name: created.Name, UID: string(created.UID), Outcome: sandbox.OpSucceeded}
}

// ReadSecretGatewayToken reads the unprojected gateway-token key from the original
// instance Secret ONLY after verifying exact Secret UID, ownership labels, creationID,
// and SHA-256 digest match. Never includes the token value in errors.
func (a *SandboxAdapter) ReadSecretGatewayToken(ctx context.Context, sandboxID, expectedSecretUID, expectedCreationID, expectedTokenSHA256 string) (string, error) {
	if !daemonv1.IsValidSandboxID(sandboxID) || expectedSecretUID == "" || !IsValidSandboxCreationID(expectedCreationID) || !daemonv1.IsValidSHA256Hex(expectedTokenSHA256) {
		return "", fmt.Errorf("%w: invalid gateway Secret verification parameters", sandbox.ErrRuntimeSecretInvalid)
	}
	name := SandboxSecretName(sandboxID)
	callCtx, cancel := a.withRequestTimeout(ctx)
	defer cancel()
	sec, err := a.provisionClient.CoreV1().Secrets(a.execNamespace).Get(callCtx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", fmt.Errorf("%w: Secret not found", sandbox.ErrRuntimeSecretInvalid)
	}
	if err != nil {
		return "", fmt.Errorf("get sandbox Secret for gateway token: %w", err)
	}
	if string(sec.UID) != expectedSecretUID ||
		!sandboxLabelsMatch(sec.Labels, SandboxOwnershipLabels(sandboxID)) ||
		sec.Labels[LabelSandboxCreationID] != expectedCreationID {
		return "", fmt.Errorf("%w: Secret UID, ownership labels, or creation-id mismatch", sandbox.ErrRuntimeSecretInvalid)
	}
	raw, ok := sec.Data[SandboxGatewayTokenSecretKey]
	if !ok || len(raw) == 0 {
		return "", fmt.Errorf("%w: Secret missing gateway token key", sandbox.ErrRuntimeSecretInvalid)
	}
	tok := string(raw)
	if !utf8.ValidString(tok) || strings.TrimSpace(tok) != tok || strings.ContainsAny(tok, " \t\r\n\x00") {
		return "", fmt.Errorf("%w: Secret gateway token format invalid", sandbox.ErrRuntimeSecretInvalid)
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != expectedTokenSHA256 {
		return "", fmt.Errorf("%w: Secret gateway token digest mismatch", sandbox.ErrRuntimeSecretInvalid)
	}
	return tok, nil
}

// CreatePod renders and creates the Pod using the dedicated provision clientset.
func (a *SandboxAdapter) CreatePod(ctx context.Context, spec sandbox.PodSpec) sandbox.CreateResult {
	name := SandboxPodName(spec.SandboxID)
	pod, err := renderSandboxPod(a.execNamespace, spec, a.now())
	if err != nil {
		return sandbox.CreateResult{Name: name, Outcome: sandbox.OpNeverStarted, Err: err}
	}
	callCtx, cancel := a.withRequestTimeout(ctx)
	defer cancel()
	created, err := a.provisionClient.CoreV1().Pods(a.execNamespace).Create(sandboxMutationContext(callCtx), pod, metav1.CreateOptions{})
	if err != nil {
		return sandbox.CreateResult{Name: name, Outcome: classifyCreateError(err), Err: fmt.Errorf("create sandbox Pod: %w", err)}
	}
	return sandbox.CreateResult{Name: created.Name, UID: string(created.UID), Outcome: sandbox.OpSucceeded}
}

// GetSecret reads and verifies ownership of the instance Secret using the provision budget.
func (a *SandboxAdapter) GetSecret(ctx context.Context, sandboxID string) (sandbox.ObservedSecret, error) {
	return a.getSandboxSecret(ctx, a.provisionClient, sandboxID)
}

// GetSecretForCleanup reads and verifies ownership of the instance Secret using the cleanup budget.
func (a *SandboxAdapter) GetSecretForCleanup(ctx context.Context, sandboxID string) (sandbox.ObservedSecret, error) {
	return a.getSandboxSecret(ctx, a.cleanupClient, sandboxID)
}

func (a *SandboxAdapter) getSandboxSecret(ctx context.Context, cs kubernetes.Interface, sandboxID string) (sandbox.ObservedSecret, error) {
	if !daemonv1.IsValidSandboxID(sandboxID) {
		return sandbox.ObservedSecret{}, errors.New("invalid sandboxId")
	}
	name := SandboxSecretName(sandboxID)
	callCtx, cancel := a.withRequestTimeout(ctx)
	defer cancel()
	sec, err := cs.CoreV1().Secrets(a.execNamespace).Get(callCtx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return sandbox.ObservedSecret{Exists: false, Name: name}, nil
	}
	if err != nil {
		return sandbox.ObservedSecret{}, fmt.Errorf("get sandbox Secret: %w", err)
	}
	return sandbox.ObservedSecret{
		Exists:     true,
		Name:       sec.Name,
		UID:        string(sec.UID),
		Owned:      sandboxLabelsMatch(sec.Labels, SandboxOwnershipLabels(sandboxID)),
		CreationID: sec.Labels[LabelSandboxCreationID],
	}, nil
}

// GetPod reads current K8s Pod UID, IP, phase, deletion/termination state, and
// ownership using the normal provision/observation budget.
func (a *SandboxAdapter) GetPod(ctx context.Context, sandboxID string) (sandbox.ObservedPod, error) {
	return a.getSandboxPod(ctx, a.provisionClient, sandboxID)
}

// GetPodForCleanup reads current K8s Pod state using the isolated cleanup budget.
func (a *SandboxAdapter) GetPodForCleanup(ctx context.Context, sandboxID string) (sandbox.ObservedPod, error) {
	return a.getSandboxPod(ctx, a.cleanupClient, sandboxID)
}

func (a *SandboxAdapter) getSandboxPod(ctx context.Context, cs kubernetes.Interface, sandboxID string) (sandbox.ObservedPod, error) {
	if !daemonv1.IsValidSandboxID(sandboxID) {
		return sandbox.ObservedPod{}, errors.New("invalid sandboxId")
	}
	name := SandboxPodName(sandboxID)
	callCtx, cancel := a.withRequestTimeout(ctx)
	defer cancel()
	pod, err := cs.CoreV1().Pods(a.execNamespace).Get(callCtx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return sandbox.ObservedPod{Exists: false, Name: name}, nil
	}
	if err != nil {
		return sandbox.ObservedPod{}, fmt.Errorf("get sandbox Pod: %w", err)
	}
	obs := sandbox.ObservedPod{
		Exists:     true,
		Name:       pod.Name,
		UID:        string(pod.UID),
		IP:         pod.Status.PodIP,
		Phase:      string(pod.Status.Phase),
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

// DeletePod deletes only the exact Pod matching expectedUID via Preconditions.UID
// using the isolated cleanup budget. Accepted delete (Gone=false) != confirmed gone (Gone=true).
func (a *SandboxAdapter) DeletePod(ctx context.Context, sandboxID, expectedUID string) sandbox.DeleteResult {
	if !daemonv1.IsValidSandboxID(sandboxID) || expectedUID == "" {
		return sandbox.DeleteResult{Outcome: sandbox.OpNeverStarted, Err: errors.New("valid sandboxId and expectedUID are required")}
	}
	obs, err := a.GetPodForCleanup(ctx, sandboxID)
	if err != nil {
		return sandbox.DeleteResult{Outcome: sandbox.OpUnknown, Err: err}
	}
	if !obs.Exists {
		return sandbox.DeleteResult{Outcome: sandbox.OpSucceeded, Gone: true}
	}
	if !obs.Owned || obs.UID != expectedUID {
		return sandbox.DeleteResult{
			Outcome:     sandbox.OpRejected,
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

// DeleteSecret deletes only the exact Secret matching expectedUID via Preconditions.UID
// using the isolated cleanup budget.
func (a *SandboxAdapter) DeleteSecret(ctx context.Context, sandboxID, expectedUID string) sandbox.DeleteResult {
	if !daemonv1.IsValidSandboxID(sandboxID) || expectedUID == "" {
		return sandbox.DeleteResult{Outcome: sandbox.OpNeverStarted, Err: errors.New("valid sandboxId and expectedUID are required")}
	}
	obs, err := a.GetSecretForCleanup(ctx, sandboxID)
	if err != nil {
		return sandbox.DeleteResult{Outcome: sandbox.OpUnknown, Err: err}
	}
	if !obs.Exists {
		return sandbox.DeleteResult{Outcome: sandbox.OpSucceeded, Gone: true}
	}
	if !obs.Owned || obs.UID != expectedUID {
		return sandbox.DeleteResult{
			Outcome:     sandbox.OpRejected,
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

func classifyCreateError(err error) string {
	if apierrors.IsAlreadyExists(err) {
		return sandbox.OpAlreadyExists
	}
	if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) || apierrors.IsBadRequest(err) || apierrors.IsUnauthorized(err) {
		return sandbox.OpRejected
	}
	var statusErr *apierrors.StatusError
	if errors.As(err, &statusErr) {
		code := int(statusErr.ErrStatus.Code)
		if code >= http.StatusBadRequest && code < http.StatusInternalServerError && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests {
			return sandbox.OpRejected
		}
	}
	return sandbox.OpUnknown
}

func classifyDeleteResult(what string, err error) sandbox.DeleteResult {
	if err == nil {
		return sandbox.DeleteResult{Outcome: sandbox.OpSucceeded, Gone: false}
	}
	if apierrors.IsNotFound(err) {
		return sandbox.DeleteResult{Outcome: sandbox.OpSucceeded, Gone: true}
	}
	if apierrors.IsConflict(err) {
		return sandbox.DeleteResult{
			Outcome:     sandbox.OpRejected,
			UIDMismatch: true,
			Err:         fmt.Errorf("delete sandbox %s UID precondition conflict: %w", what, err),
		}
	}
	if apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) {
		return sandbox.DeleteResult{Outcome: sandbox.OpRejected, Err: fmt.Errorf("delete sandbox %s rejected: %w", what, err)}
	}
	return sandbox.DeleteResult{Outcome: sandbox.OpUnknown, Err: fmt.Errorf("delete sandbox %s outcome unknown: %w", what, err)}
}
