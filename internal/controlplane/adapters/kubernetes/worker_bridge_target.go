package k8s

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/workercontract"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	bridgeTargetConfigMap     = "paseo-central-worker-targets"
	bridgeTLSMount            = "/etc/paseo-central/bridge/"
	bridgeWriteInitialBackoff = 15 * time.Millisecond
	bridgeWriteMaxBackoff     = 250 * time.Millisecond
	bridgeWriteRetryWindow    = 2 * time.Second
	bridgeWriteMaxAttempts    = 10
)

var bridgePodUIDPattern = regexp.MustCompile(`^[a-z0-9-]+$`)
var errBridgePodChanged = errors.New("bridge Worker Pod changed during verification")

func workerCheckFailure(stage string, err error) error {
	reason, temporary := "unclassified", false
	var networkError net.Error
	var certError *tls.CertificateVerificationError
	switch {
	case errors.Is(err, context.Canceled):
		reason = "canceled"
	case apierrors.IsNotFound(err), errors.Is(err, environment.ErrObjectNotFound):
		reason = "not_found"
	case apierrors.IsUnauthorized(err), apierrors.IsForbidden(err), errors.As(err, &certError):
		reason = "authentication"
	case errors.Is(err, environment.ErrBridgeTargetChanged), errors.Is(err, errBridgePodChanged):
		reason = "target_changed"
	case errors.Is(err, environment.ErrConflict), errors.Is(err, environment.ErrSpecDrift), errors.Is(err, environment.ErrInvalidSpec):
		reason = "invalid_state"
	case apierrors.IsConflict(err):
		reason, temporary = "conflict", true
	case apierrors.IsTooManyRequests(err):
		reason, temporary = "api_throttled", true
	case clientThrottleDeadline(err):
		reason, temporary = "client_throttle_deadline", true
	case apierrors.IsTimeout(err), apierrors.IsServerTimeout(err), errors.Is(err, context.DeadlineExceeded),
		errors.As(err, &networkError) && networkError.Timeout():
		reason, temporary = "timeout", true
	case errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.ECONNABORTED),
		errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EPIPE):
		reason, temporary = "transport", true
	case apierrors.IsServiceUnavailable(err):
		reason, temporary = "api_unavailable", true
	}
	return &environment.WorkerCheckError{Stage: stage, Reason: reason, Temporary: temporary, Err: err}
}

// client-go and x/time/rate do not type the error for a request that cannot
// get a token before its deadline. Match only that wrapped limiter failure.
func clientThrottleDeadline(err error) bool {
	const wait = "rate: Wait(n=1) would exceed context deadline"
	for cause := errors.Unwrap(err); cause != nil; cause = errors.Unwrap(err) {
		if cause.Error() == wait && err.Error() == "client rate limiter Wait returned an error: "+wait {
			return true
		}
		err = cause
	}
	return false
}

func bridgePodWiringMatches(dep *appsv1.Deployment, id string, bridge *environment.BridgeWorker, allowShared bool) bool {
	// Generate just the bridge-specific fields. Retained claim names and other
	// platform projections are checked by reconcile, and inherited from the
	// verified current template when comparing the Pod below it.
	want := &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
		Containers: []corev1.Container{{Ports: make([]corev1.ContainerPort, 1)}},
	}}}}
	spec := environment.WorkerSpec{ContainerID: id, Bridge: bridge}
	if renderBridgePod(want, spec) != nil {
		return false
	}
	pod := dep.Spec.Template.Spec
	if len(pod.Containers) != 1 {
		return false
	}
	live, expected := pod.Containers[0], want.Spec.Template.Spec.Containers[0]
	if !reflect.DeepEqual(live.Command, []string{"/usr/local/bin/resident-start"}) || !reflect.DeepEqual(live.Args, expected.Args) || probeDrifts(live.ReadinessProbe, expected.ReadinessProbe) {
		return false
	}
	for _, env := range append(expected.Env, bridgeFieldEnv(workerPodUIDEnv, "metadata.uid")) {
		count := 0
		for _, actual := range live.Env {
			if actual.Name == env.Name {
				if !reflect.DeepEqual(actual, env) {
					return false
				}
				count++
			}
		}
		if count != 1 {
			return false
		}
	}
	for i, volume := range want.Spec.Template.Spec.Volumes {
		found := false
		for _, v := range pod.Volumes {
			if v.Name == volume.Name {
				found = sameBridgeVolume(v, volume) ||
					volume.Name == bridgeVolume && matchesBridgeCredentials(v, id, allowShared)
				break
			}
		}
		if !found {
			return false
		}
		found = false
		for _, mount := range live.VolumeMounts {
			if mount.MountPath == expected.VolumeMounts[i].MountPath {
				found = reflect.DeepEqual(mount, expected.VolumeMounts[i])
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// Older Workers may use only TLS or an optional instance source.
func matchesBridgeCredentials(live corev1.Volume, id string, allowShared bool) bool {
	if live.Secret != nil {
		return sameBridgeVolume(live, bridgeCredentials(id, false))
	}
	if sameBridgeVolume(live, legacyCustomBridgeCredentials(id)) {
		return true
	}
	if !allowShared {
		return false
	}
	if sameBridgeVolume(live, bridgeCredentials(id, true)) {
		return true
	}
	// Accept pre-upgrade 2-source shared Pods (optional and required MCP).
	// Reconcile retains the optional 2-source layout until a template update,
	// while still converging the required MCP layout.
	legacyShared := legacySharedMCPBridgeCredentials(id)
	if sameBridgeVolume(live, legacyShared) {
		return true
	}
	legacyShared.Projected.Sources[1].Secret.Optional = nil
	return sameBridgeVolume(live, legacyShared)
}

func sameBridgeVolume(live, want corev1.Volume) bool {
	if want.Projected != nil {
		return reflect.DeepEqual(live.Projected, want.Projected)
	}
	if want.Secret != nil {
		return live.Secret != nil && live.Secret.SecretName == want.Secret.SecretName &&
			reflect.DeepEqual(live.Secret.DefaultMode, want.Secret.DefaultMode) &&
			(live.Secret.Optional == nil || !*live.Secret.Optional) && sameKeyToPath(live.Secret.Items, want.Secret.Items)
	}
	return want.ConfigMap != nil && live.ConfigMap != nil && live.ConfigMap.Name == want.ConfigMap.Name &&
		reflect.DeepEqual(live.ConfigMap.DefaultMode, want.ConfigMap.DefaultMode) &&
		(live.ConfigMap.Optional == nil || !*live.ConfigMap.Optional) && sameKeyToPath(live.ConfigMap.Items, want.ConfigMap.Items)
}

func (c *Client) currentBridgePod(ctx context.Context, spec environment.WorkerSpec, refs environment.ObjectRefs) (environment.ResidentPod, error) {
	combination := environment.ResidentCombination{Base: environment.ResidentImage(spec.Image), Agents: make(map[string]environment.ResidentImage, len(spec.AgentImages))}
	for name, image := range spec.AgentImages {
		combination.Agents[name] = environment.ResidentImage(image)
	}
	obs, err := c.observeResident(ctx, spec.ContainerID, refs, &combination, spec.Bridge, spec.CustomEnabled)
	if err != nil {
		return environment.ResidentPod{}, err
	}
	if obs.DesiredReplicas == 1 && obs.TemplateMatches && len(obs.Pods) == 1 {
		pod := obs.Pods[0]
		if pod.Target && !pod.Terminating && bridgePodUIDPattern.MatchString(pod.UID) {
			return pod, nil
		}
	}
	return environment.ResidentPod{}, nil
}

// WaitBridgeReady uses the existing lifecycle deadline. The Pod exists before
// kubelet can mount the required Secret, so certificate delivery comes first.
func (c *Client) WaitBridgeReady(ctx context.Context, spec environment.WorkerSpec, refs environment.ObjectRefs) error {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		pod, cert, _, _, err := c.prepareBridgePod(ctx, spec, refs)
		if err != nil && !errors.Is(err, errBridgePodChanged) {
			return err
		}
		if cert != nil && pod.Ready && pod.Initialized {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for current bridge Worker Pod: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

func (c *Client) waitBridgeStopped(ctx context.Context, refs environment.ObjectRefs) error {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		pods, err := c.clientset.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: LabelWorker + "=" + refs.Deployment})
		if err != nil {
			return fmt.Errorf("observe old bridge Worker termination: %w", err)
		}
		if len(pods.Items) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for old bridge Worker termination: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

func (c *Client) revokeBridgeWorker(ctx context.Context, refs environment.ObjectRefs) error {
	return errors.Join(c.ClearBridgeTarget(ctx, refs.ContainerID), c.removeBridgeLeaf(ctx, refs))
}

// ClearBridgeTarget withdraws a selected Worker's entry without reading trust
// material. The caller owns the per-container lifecycle operation.
func (c *Client) ClearBridgeTarget(ctx context.Context, containerID string) error {
	return c.withdrawBridgeTarget(ctx, containerID)
}

func (c *Client) bridgeServiceDNS(ctx context.Context, refs environment.ObjectRefs) (string, error) {
	svc, err := c.clientset.CoreV1().Services(c.namespace).Get(ctx, refs.Service, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("get bridge Worker service: %w", err)
	}
	if err := verifyOwnership("bridge Worker service", svc.Name, svc.Labels, bridgeWorkerLabels(refs)); err != nil {
		return "", err
	}
	if err := validateBridgeService(svc, refs.Deployment); err != nil {
		return "", err
	}
	return svc.Name + "." + c.namespace + ".svc.cluster.local", nil
}

func validateBridgeService(svc *corev1.Service, deployment string) error {
	if svc.Spec.Type != corev1.ServiceTypeClusterIP || svc.Spec.PublishNotReadyAddresses || !reflect.DeepEqual(svc.Spec.Selector, map[string]string{LabelWorker: deployment}) {
		return fmt.Errorf("bridge Service must route to its ready resident Pod: %w", environment.ErrSpecDrift)
	}
	for _, port := range svc.Spec.Ports {
		if port.Name == "bridge" && port.Port == bridgePort && port.TargetPort.IntVal == bridgePort && (port.Protocol == corev1.ProtocolTCP || port.Protocol == "") {
			return nil
		}
	}
	return fmt.Errorf("bridge TLS Service port missing: %w", environment.ErrSpecDrift)
}

type bridgeSyncDecision uint8

const (
	bridgeSyncPreserve  bridgeSyncDecision = iota // Observation/CP/publish failure: keep published target
	bridgeSyncWithdraw                            // Definitive Worker/binding invalidation: withdraw target
	bridgeSyncWithdrawn                           // Target withdrawal already handled in this pass
	bridgeSyncPublish                             // Ready Worker + valid leaf: verify endpoint and commit
)

func isDefinitiveObserveError(err error) bool {
	return errors.Is(err, environment.ErrObjectNotFound) ||
		apierrors.IsNotFound(err) ||
		errors.Is(err, environment.ErrConflict) ||
		errors.Is(err, environment.ErrSpecDrift) ||
		errors.Is(err, environment.ErrInvalidSpec)
}

func isDefinitiveServiceError(err error) bool {
	return apierrors.IsNotFound(err) ||
		errors.Is(err, environment.ErrConflict) ||
		errors.Is(err, environment.ErrSpecDrift)
}

// isWorkerPeerCertError matches only TLS server-certificate verification
// failures from a direct mTLS probe to the Worker endpoint (never K8s API or
// CP's own probe client certificate).
func isWorkerPeerCertError(err error) bool {
	var certError *tls.CertificateVerificationError
	var invalidCert x509.CertificateInvalidError
	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	return errors.Is(err, errBridgePodChanged) ||
		errors.As(err, &certError) ||
		errors.As(err, &invalidCert) ||
		errors.As(err, &unknownAuth) ||
		errors.As(err, &hostErr)
}

func (c *Client) lockBridgePublication(ctx context.Context) (func(), bool, error) {
	c.bridgeWriteOnce.Do(func() { c.bridgeWriteSem = make(chan struct{}, 1) })
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	select {
	case c.bridgeWriteSem <- struct{}{}:
		return func() { <-c.bridgeWriteSem }, false, nil
	default:
	}
	select {
	case c.bridgeWriteSem <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-c.bridgeWriteSem
			return nil, true, err
		}
		return func() { <-c.bridgeWriteSem }, true, nil
	case <-ctx.Done():
		return nil, true, ctx.Err()
	}
}

func (c *Client) bridgeReader() *Client {
	if c.bridgeReads == nil {
		return c
	}
	return &Client{clientset: c.bridgeReads, namespace: c.namespace, bridge: c.bridge, bridgeDial: c.bridgeDial, manifest: c.manifest}
}

func (c *Client) bridgeAdmissionReader() *Client {
	if c.bridgeAdmission != nil {
		return &Client{clientset: c.bridgeAdmission, namespace: c.namespace, bridge: c.bridge, bridgeDial: c.bridgeDial, manifest: c.manifest}
	}
	return c.bridgeReader()
}

func (c *Client) prepareBridgePod(ctx context.Context, spec environment.WorkerSpec, refs environment.ObjectRefs) (environment.ResidentPod, *x509.Certificate, string, bridgeSyncDecision, error) {
	var empty environment.ResidentPod
	if spec.Bridge == nil || spec.ContainerID != refs.ContainerID {
		return empty, nil, "", bridgeSyncWithdraw, fmt.Errorf("bridge Worker binding invalid: %w", environment.ErrInvalidSpec)
	}
	if c.bridge == nil {
		return empty, nil, "", bridgeSyncPreserve, fmt.Errorf("bridge Worker trust unavailable: %w", environment.ErrInvalidSpec)
	}
	reader := c.bridgeReader()
	pod, err := reader.currentBridgePod(ctx, spec, refs)
	if err != nil {
		if isDefinitiveObserveError(err) {
			return empty, nil, "", bridgeSyncWithdraw, err
		}
		return empty, nil, "", bridgeSyncPreserve, err
	}
	if pod.UID == "" {
		return empty, nil, "", bridgeSyncWithdraw, nil
	}
	if pod.Failure == "image_pull_failed" {
		return pod, nil, "", bridgeSyncWithdraw, environment.ErrImagePullBackoff
	}
	podUnready := !pod.Ready || !pod.Initialized
	dns, err := reader.bridgeServiceDNS(ctx, refs)
	if err != nil {
		if podUnready || isDefinitiveServiceError(err) {
			return pod, nil, "", bridgeSyncWithdraw, err
		}
		return pod, nil, "", bridgeSyncPreserve, err
	}
	sec, err := reader.bridgeSecret(ctx, refs)
	if err != nil {
		if podUnready || errors.Is(err, environment.ErrConflict) {
			return pod, nil, "", bridgeSyncWithdraw, err
		}
		return pod, nil, "", bridgeSyncPreserve, err
	}
	if sec != nil && sec.Annotations[bridgePodUIDKey] == pod.UID {
		leaf, err := c.bridge.projectedLeaf(sec, pod.UID, dns)
		if err != nil {
			return pod, nil, "", bridgeSyncWithdraw, err
		}
		if podUnready {
			return pod, leaf, dns, bridgeSyncWithdraw, nil
		}
		return pod, leaf, dns, bridgeSyncPublish, nil
	}
	if err := c.withdrawBridgeTarget(ctx, refs.ContainerID); err != nil {
		return pod, nil, "", bridgeSyncWithdrawn, err
	}
	// Target withdrawal already completed in this pass; every subsequent
	// outcome returns bridgeSyncWithdrawn so SyncBridgeTarget does not
	// issue a duplicate withdrawal write.
	// A new leaf must be issued before Ready and only for the current Pod. A
	// Ready Pod with missing or mismatched delivery needs explicit replacement.
	data, err := c.bridge.issue(pod.UID, dns, time.Now())
	if err != nil {
		return pod, nil, "", bridgeSyncWithdrawn, err
	}
	latest, err := reader.currentBridgePod(ctx, spec, refs)
	if err != nil {
		return pod, nil, "", bridgeSyncWithdrawn, err
	}
	if latest.UID != pod.UID || latest.Name != pod.Name {
		return pod, nil, "", bridgeSyncWithdrawn, errBridgePodChanged
	}
	if latest.Ready {
		return latest, nil, "", bridgeSyncWithdrawn, fmt.Errorf("replace ready bridge Worker with missing or mismatched leaf: %w", environment.ErrSpecDrift)
	}
	secrets := c.clientset.CoreV1().Secrets(c.namespace)
	if sec == nil {
		sec, err = secrets.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: bridgeSecretName(refs.ContainerID), Labels: bridgeWorkerLabels(refs), Annotations: map[string]string{bridgePodUIDKey: pod.UID},
		}, Data: data}, metav1.CreateOptions{})
	} else {
		if sec.Annotations[bridgePodUIDKey] == "" {
			return latest, nil, "", bridgeSyncWithdrawn, fmt.Errorf("bridge Secret has no issuing Pod UID: %w", environment.ErrSpecDrift)
		}
		sec.Data = data
		sec.Annotations[bridgePodUIDKey] = pod.UID
		sec, err = secrets.Update(ctx, sec, metav1.UpdateOptions{})
	}
	if err != nil {
		// Do not propagate a Secret write's server-side validation detail to logs.
		if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
			return latest, nil, "", bridgeSyncWithdrawn, errBridgePodChanged
		}
		return latest, nil, "", bridgeSyncWithdrawn, fmt.Errorf("store bridge Worker leaf Secret failed (%s): %w", apierrors.ReasonForError(err), environment.ErrOperatorUnavailable)
	}
	leaf, err := c.bridge.projectedLeaf(sec, pod.UID, dns)
	return latest, leaf, dns, bridgeSyncWithdrawn, err
}

func (t *bridgeTrust) projectedLeaf(sec *corev1.Secret, uid, dns string) (*x509.Certificate, error) {
	pair, err := tls.X509KeyPair(sec.Data[bridgeCertKey], sec.Data[bridgePrivateKey])
	if err != nil || len(pair.Certificate) > 2 || (len(pair.Certificate) == 2 && !bytes.Equal(pair.Certificate[1], t.issuer.Raw)) ||
		!hasBridgeIdentity(pair.Leaf, bridgeIdentity+"worker/"+uid, x509.ExtKeyUsageServerAuth) || !bytes.Equal(sec.Data[bridgeClientCA], t.clientCAPEM) {
		return nil, fmt.Errorf("replace bridge Worker with invalid leaf delivery: %w", environment.ErrSpecDrift)
	}
	// Check the issuance and DNS separately from time. An expired leaf is
	// eligible for deliberate replacement by reconcile, even while unready.
	if _, err := pair.Leaf.Verify(x509.VerifyOptions{Roots: t.workerRoots, DNSName: dns, CurrentTime: pair.Leaf.NotBefore, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		return nil, fmt.Errorf("replace bridge Worker with unverifiable leaf delivery: %w", environment.ErrSpecDrift)
	}
	return pair.Leaf, nil
}

type bridgeTarget struct {
	URL           string `json:"url"`
	PodUID        string `json:"podUid"`
	TLSServerName string `json:"tlsServerName"`
	WorkerCAFile  string `json:"workerCaFile"`
	ClientCert    string `json:"clientCertFile"`
	ClientKey     string `json:"clientKeyFile"`
}

func targetForPod(uid, dns string) *bridgeTarget {
	return &bridgeTarget{
		URL: "wss://" + net.JoinHostPort(dns, strconv.Itoa(bridgePort)) + workercontract.ProcessEndpoint, PodUID: uid, TLSServerName: dns,
		WorkerCAFile: bridgeTLSMount + "worker-ca.pem", ClientCert: bridgeTLSMount + "client.pem", ClientKey: bridgeTLSMount + "client.key",
	}
}

func bridgeTargetJSON(target *bridgeTarget) string {
	data, _ := json.Marshal(struct {
		Target *bridgeTarget `json:"target"`
	}{target})
	return string(data)
}

func targetConfigLabels() map[string]string {
	return map[string]string{LabelManagedBy: ManagedByValue, "agentplatform.io/paseo-central-worker-targets": "true"}
}

type bridgePublishCheck struct {
	recheckPod func(context.Context) (bool, error)
	checkUID   func() error
}

func (c *Client) withdrawBridgeTarget(ctx context.Context, id string) error {
	_, err := c.commitBridgeTargetKey(ctx, id, bridgeTargetJSON(nil), nil)
	return err
}

// Empty value forgets a permanently purged Worker; Release retains its withdrawn target.
func (c *Client) deleteBridgeTarget(ctx context.Context, id string) error {
	_, err := c.commitBridgeTargetKey(ctx, id, "", nil)
	return err
}

func (c *Client) verifyAndCommitBridgeTarget(ctx context.Context, spec environment.WorkerSpec, refs environment.ObjectRefs, target *bridgeTarget, leaf *x509.Certificate, uid func() string) (bool, error) {
	reader := c.bridgeReader()
	workerInvalid, err := reader.verifyBridgeTargetEvidence(ctx, spec, refs, target, leaf)
	if err != nil {
		return workerInvalid, err
	}
	if uid() != target.PodUID {
		return true, workerCheckFailure("pod_after_probe", errBridgePodChanged)
	}
	check := &bridgePublishCheck{
		recheckPod: func(recheckCtx context.Context) (bool, error) {
			return reader.confirmBridgePodFresh(recheckCtx, refs, target.PodUID)
		},
		checkUID: func() error {
			if uid() != target.PodUID {
				return workerCheckFailure("pod_after_probe", errBridgePodChanged)
			}
			return nil
		},
	}
	return c.commitBridgeTargetKey(ctx, refs.ContainerID, bridgeTargetJSON(target), check)
}

// Each write changes one key. Process-local serialization avoids internal
// ConfigMap resourceVersion contention while keeping mTLS probes, Pod freshness
// rechecks, and conflict retry backoff outside the global write lock. External
// 409/AlreadyExists conflicts retry within a bounded context-aware window.
func (c *Client) commitBridgeTargetKey(ctx context.Context, id, value string, publish *bridgePublishCheck) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	maps := c.clientset.CoreV1().ConfigMaps(c.namespace)
	key := id + ".json"
	attemptCtx := ctx
	var lastErr error
	backoff := bridgeWriteInitialBackoff
	for conflicts := 0; conflicts < bridgeWriteMaxAttempts; {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if lastErr != nil && attemptCtx.Err() != nil {
			return false, lastErr
		}
		var (
			cm       *corev1.ConfigMap
			notFound bool
			seq      uint64
		)
		if publish != nil {
			seq = c.bridgeWriteSeq.Load()
			var err error
			cm, err = maps.Get(attemptCtx, bridgeTargetConfigMap, metav1.GetOptions{})
			notFound = apierrors.IsNotFound(err)
			if err != nil && !notFound {
				return false, commitRetryErr(ctx, attemptCtx, lastErr, err)
			}
			if !notFound {
				if err := verifyOwnership("Central target ConfigMap", cm.Name, cm.Labels, targetConfigLabels()); err != nil {
					return false, err
				}
				if cm.Data[key] == value {
					return false, nil
				}
			}
			// Always confirm Pod freshness strictly after ConfigMap GET completes
			// and outside the global write lock so slow GETs cannot publish a stale
			// Pod and background Pod LISTs never stall Release/Restart/Purge.
			if workerInvalid, err := publish.recheckPod(attemptCtx); err != nil {
				return workerInvalid, commitRetryErr(ctx, attemptCtx, lastErr, err)
			}
		}
		retryLocal, err := c.tryCommitBridgeTarget(attemptCtx, key, value, cm, notFound, seq, publish)
		if retryLocal {
			continue
		}
		if err == nil {
			return false, nil
		}
		if errors.Is(err, errBridgePodChanged) {
			return true, err
		}
		if !(apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)) {
			return false, commitRetryErr(ctx, attemptCtx, lastErr, err)
		}
		if lastErr == nil {
			var cancel context.CancelFunc
			attemptCtx, cancel = context.WithTimeout(ctx, bridgeWriteRetryWindow)
			defer cancel()
		}
		lastErr = err
		conflicts++
		if conflicts >= bridgeWriteMaxAttempts {
			break
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, ctx.Err()
		case <-attemptCtx.Done():
			timer.Stop()
			return false, lastErr
		case <-timer.C:
		}
		backoff = min(backoff*2, bridgeWriteMaxBackoff)
	}
	return false, lastErr
}

func (c *Client) tryCommitBridgeTarget(ctx context.Context, key, value string, cm *corev1.ConfigMap, notFound bool, expectSeq uint64, publish *bridgePublishCheck) (bool, error) {
	unlock, waited, err := c.lockBridgePublication(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	maps := c.clientset.CoreV1().ConfigMaps(c.namespace)
	if publish != nil {
		// If we waited for the lock or another local writer committed since our
		// ConfigMap snapshot, discard the old evidence and re-read outside the lock.
		if waited || c.bridgeWriteSeq.Load() != expectSeq {
			return true, nil
		}
		if err := publish.checkUID(); err != nil {
			return false, err
		}
	} else {
		cm, err = maps.Get(ctx, bridgeTargetConfigMap, metav1.GetOptions{})
		notFound = apierrors.IsNotFound(err)
		if err != nil && !notFound {
			return false, err
		}
		if notFound && value == "" {
			return false, nil
		}
		if !notFound {
			if err := verifyOwnership("Central target ConfigMap", cm.Name, cm.Labels, targetConfigLabels()); err != nil {
				return false, err
			}
			if cm.Data[key] == value {
				return false, nil
			}
		}
	}
	if notFound {
		_, err = maps.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: bridgeTargetConfigMap, Labels: targetConfigLabels()},
			Data:       map[string]string{key: value},
		}, metav1.CreateOptions{})
	} else {
		if value == "" {
			delete(cm.Data, key)
		} else {
			if cm.Data == nil {
				cm.Data = make(map[string]string, 1)
			}
			cm.Data[key] = value
		}
		_, err = maps.Update(ctx, cm, metav1.UpdateOptions{})
	}
	if err == nil {
		c.bridgeWriteSeq.Add(1)
	}
	return false, err
}

func commitRetryErr(parent, attempt context.Context, lastErr, err error) error {
	if lastErr != nil && parent.Err() == nil && attempt.Err() != nil {
		return lastErr
	}
	return err
}

func (c *Client) probeWorker(ctx context.Context, target *bridgeTarget, leaf *x509.Certificate, dial func(context.Context, string, string) (net.Conn, error)) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	probe, err := c.probeCertificate(ctx)
	if err != nil {
		// CP's own probe identity failed to load/refresh; never attribute that to the Worker.
		return false, err
	}
	transport := &http.Transport{DisableKeepAlives: true, DialContext: dial, TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS13, RootCAs: c.bridge.workerRoots, ServerName: target.TLSServerName,
		Certificates: []tls.Certificate{*probe}, NextProtos: []string{"http/1.1"},
		VerifyConnection: func(state tls.ConnectionState) error {
			cert := state.PeerCertificates[0]
			if !hasBridgeIdentity(cert, bridgeIdentity+"worker/"+target.PodUID, x509.ExtKeyUsageServerAuth) || !bytes.Equal(cert.Raw, leaf.Raw) {
				return errBridgePodChanged
			}
			return nil
		},
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+net.JoinHostPort(target.TLSServerName, strconv.Itoa(bridgePort))+"/", nil)
	if err != nil {
		return false, err
	}
	// TLS 1.3 clients can return from handshake before the server has accepted
	// their certificate. Require an HTTP response on that authenticated channel.
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return isWorkerPeerCertError(err), fmt.Errorf("verify private bridge endpoint: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		return false, fmt.Errorf("unexpected authenticated bridge probe status %d", resp.StatusCode)
	}
	return false, nil
}

func (c *Client) WorkerTerminalAvailable(ctx context.Context, workerID, uid, dns string) bool {
	if c.bridge == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	transport, err := c.verifiedWorkerHTTPTransport(ctx, uid, dns)
	if err != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://"+net.JoinHostPort(dns, strconv.Itoa(terminalPort))+"/v1/terminal", nil)
	if err != nil {
		return false
	}
	req.Header.Set("X-AP-Worker-ID", workerID)
	req.Header.Set("X-AP-Pod-UID", uid)
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusNoContent
}

func (c *Client) WorkerSkillsAvailable(ctx context.Context, uid, dns string) bool {
	if c.bridge == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	transport, err := c.verifiedWorkerHTTPTransport(ctx, uid, dns)
	if err != nil {
		return false
	}
	endpoint := "https://" + net.JoinHostPort(dns, strconv.Itoa(bridgePort)) + "/v1/skills?podUid=" + url.QueryEscape(uid)
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, endpoint, nil)
	if err != nil {
		return false
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusNoContent &&
		resp.Header.Get("X-AP-Worker-Pod-UID") == uid &&
		resp.Header.Get("X-AP-Worker-Skills-Version") == "1"
}

func (c *Client) verifiedWorkerHTTPTransport(ctx context.Context, uid, dns string) (*http.Transport, error) {
	probe, err := c.probeCertificate(ctx)
	if err != nil {
		return nil, err
	}
	return &http.Transport{DisableKeepAlives: true, DialContext: c.bridgeDial, TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS13, RootCAs: c.bridge.workerRoots, ServerName: dns,
		Certificates: []tls.Certificate{*probe},
		VerifyConnection: func(state tls.ConnectionState) error {
			if !hasBridgeIdentity(state.PeerCertificates[0], bridgeIdentity+"worker/"+uid, x509.ExtKeyUsageServerAuth) {
				return errBridgePodChanged
			}
			return nil
		},
	}}, nil
}

func (c *Client) verifyBridgeTargetEvidence(ctx context.Context, spec environment.WorkerSpec, refs environment.ObjectRefs, target *bridgeTarget, leaf *x509.Certificate) (bool, error) {
	start := time.Now()
	workerInvalid, err := c.probeWorker(ctx, target, leaf, c.bridgeDial)
	tlsElapsed := time.Since(start)
	var serviceElapsed, podElapsed time.Duration
	defer func() {
		slog.DebugContext(ctx, "Paseo bridge probe timing", "tls", tlsElapsed, "service_after_probe", serviceElapsed, "pod_after_probe", podElapsed)
	}()
	if err != nil {
		return workerInvalid, workerCheckFailure("tls_probe", err)
	}
	start = time.Now()
	latestDNS, err := c.bridgeServiceDNS(ctx, refs)
	serviceElapsed = time.Since(start)
	if err != nil {
		return isDefinitiveServiceError(err), workerCheckFailure("service_after_probe", err)
	}
	if latestDNS != target.TLSServerName {
		return true, workerCheckFailure("service_after_probe", errBridgePodChanged)
	}
	start = time.Now()
	latest, err := c.currentBridgePod(ctx, spec, refs)
	podElapsed = time.Since(start)
	if err != nil {
		return isDefinitiveObserveError(err), workerCheckFailure("pod_after_probe", err)
	}
	if latest.UID != "" && latest.UID != target.PodUID {
		return true, workerCheckFailure("pod_after_probe", environment.ErrBridgeTargetChanged)
	}
	if latest.UID == "" || !latest.Ready || !latest.Initialized {
		return true, workerCheckFailure("pod_after_probe", errBridgePodChanged)
	}
	return false, nil
}

func (c *Client) confirmBridgePodFresh(ctx context.Context, refs environment.ObjectRefs, expectedUID string) (bool, error) {
	pods, err := c.clientset.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: LabelWorker + "=" + refs.Deployment})
	if err != nil {
		return false, workerCheckFailure("pod_after_probe", err)
	}
	if len(pods.Items) != 1 {
		return true, workerCheckFailure("pod_after_probe", errBridgePodChanged)
	}
	live := &pods.Items[0]
	if string(live.UID) != expectedUID {
		return true, workerCheckFailure("pod_after_probe", environment.ErrBridgeTargetChanged)
	}
	if err := verifyOwnership("bridge Worker Pod", live.Name, live.Labels, bridgeWorkerLabels(refs)); err != nil {
		return true, workerCheckFailure("pod_after_probe", err)
	}
	if live.DeletionTimestamp != nil || !podIsReady(live) {
		return true, workerCheckFailure("pod_after_probe", errBridgePodChanged)
	}
	return false, nil
}

// SyncBridgeTarget is called under the per-container lifecycle lock.
func (c *Client) SyncBridgeTarget(ctx context.Context, spec environment.WorkerSpec, refs environment.ObjectRefs, uid func() string) error {
	pod, leaf, dns, decision, err := c.prepareBridgePod(ctx, spec, refs)
	if (decision == bridgeSyncPublish || (decision == bridgeSyncPreserve && pod.UID != "")) && uid() != pod.UID {
		decision = bridgeSyncWithdraw
	}
	if err == nil && leaf != nil {
		now := time.Now()
		if !leaf.NotAfter.After(now.Add(bridgeRenewal)) {
			if (!leaf.NotAfter.After(now) || now.Before(leaf.NotBefore)) && decision != bridgeSyncWithdrawn {
				decision = bridgeSyncWithdraw
			}
			// The bridge loads its leaf once. Replace the Pod (including the key)
			// under Recreate even while unready, rather than hot-writing credentials.
			if issueErr := c.bridge.canIssue(now); issueErr == nil {
				// If definitive invalidation is already observed (expired leaf,
				// unready Pod, or WorkerOps UID mismatch), withdraw before Restart
				// so a transient pre-flight read failure inside Restart cannot
				// leave a known-invalid target published. Healthy advance renewal
				// delegates withdrawal to Restart right before Deployment update.
				var withdrawErr error
				if decision == bridgeSyncWithdraw && ctx.Err() == nil {
					withdrawErr = c.withdrawBridgeTarget(ctx, refs.ContainerID)
				}
				return errors.Join(withdrawErr, c.Restart(ctx, refs))
			} else {
				err = issueErr
				if decision == bridgeSyncPublish {
					decision = bridgeSyncPreserve
				}
			}
		}
	}
	switch decision {
	case bridgeSyncPublish:
		target := targetForPod(pod.UID, dns)
		workerInvalid, commitErr := c.verifyAndCommitBridgeTarget(ctx, spec, refs, target, leaf, uid)
		if commitErr == nil {
			return nil
		}
		if workerInvalid && ctx.Err() == nil {
			return errors.Join(commitErr, c.withdrawBridgeTarget(ctx, refs.ContainerID))
		}
		return commitErr
	case bridgeSyncWithdraw:
		if ctx.Err() != nil {
			if err != nil {
				return err
			}
			return ctx.Err()
		}
		return errors.Join(err, c.withdrawBridgeTarget(ctx, refs.ContainerID))
	case bridgeSyncWithdrawn, bridgeSyncPreserve:
		return err
	}
	return err
}

// Exactly the binding inputs used by currentBridgePod, bridgeServiceDNS and
// bridgeSecret, with agent images compared separately.
type bridgeAdmissionKey struct {
	namespace, worker, deployment, service, uid string
	base                                        environment.ImageSpec
	bridge                                      environment.BridgeWorker
	customEnabled                               bool
}

type bridgeAdmissionFlight struct {
	agents  map[string]environment.ImageSpec
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	target  *bridgeTarget
	err     error
}

type bridgeAdmissionFlights struct {
	mu     sync.Mutex
	active map[bridgeAdmissionKey]*bridgeAdmissionFlight
}

func (c *Client) admissionBridgeEvidence(ctx context.Context, spec environment.WorkerSpec, refs environment.ObjectRefs, uid string) (*bridgeTarget, error) {
	if err := ctx.Err(); err != nil {
		return nil, workerCheckFailure("worker_evidence", err)
	}
	key := bridgeAdmissionKey{
		namespace: refs.Namespace, worker: refs.ContainerID, deployment: refs.Deployment, service: refs.Service, uid: uid,
		base: spec.Image, bridge: *spec.Bridge, customEnabled: spec.CustomEnabled,
	}
	g := &c.admissionBridge
	g.mu.Lock()
	flight := g.active[key]
	if flight != nil && !maps.Equal(flight.agents, spec.AgentImages) {
		g.mu.Unlock()
		return c.bridgeAdmissionReader().readBridgeAdmissionEvidence(ctx, spec, refs, uid)
	}
	if flight == nil {
		// Each caller waits under its own deadline. Stop the shared work when
		// nobody is waiting and never reuse completed evidence.
		probeCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		flight = &bridgeAdmissionFlight{agents: spec.AgentImages, done: make(chan struct{}), cancel: cancel}
		if g.active == nil {
			g.active = make(map[bridgeAdmissionKey]*bridgeAdmissionFlight)
		}
		g.active[key] = flight
		go func() {
			defer cancel()
			flight.target, flight.err = c.bridgeAdmissionReader().readBridgeAdmissionEvidence(probeCtx, spec, refs, uid)
			g.mu.Lock()
			if g.active[key] == flight {
				delete(g.active, key)
			}
			close(flight.done)
			g.mu.Unlock()
		}()
	}
	flight.waiters++
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		flight.waiters--
		if flight.waiters == 0 && g.active[key] == flight {
			delete(g.active, key)
			flight.cancel()
		}
	}()
	select {
	case <-ctx.Done():
		return nil, workerCheckFailure("worker_evidence", ctx.Err())
	case <-flight.done:
		return flight.target, flight.err
	}
}

// VerifiedBridgePodUID checks the private endpoint and its last published target
// without mutating Kubernetes or requiring the lifecycle lock.
func (c *Client) VerifiedBridgePodUID(ctx context.Context, spec environment.WorkerSpec, refs environment.ObjectRefs, expectedUID string, uid func() string) (string, error) {
	if c.bridge == nil || spec.Bridge == nil || spec.ContainerID != refs.ContainerID {
		return "", environment.ErrInvalidSpec
	}
	runtimeUID := uid()
	if expectedUID != "" && runtimeUID != "" && runtimeUID != expectedUID {
		return "", workerCheckFailure("pod_before_probe", environment.ErrBridgeTargetChanged)
	}
	if runtimeUID == "" {
		return "", workerCheckFailure("ipc_before_probe", errBridgePodChanged)
	}
	start := time.Now()
	target, err := c.admissionBridgeEvidence(ctx, spec, refs, runtimeUID)
	evidenceElapsed := time.Since(start)
	var publicationElapsed time.Duration
	defer func() {
		slog.DebugContext(ctx, "Paseo bridge admission timing", "evidence", evidenceElapsed, "publication", publicationElapsed)
	}()
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", workerCheckFailure("published_target", err)
	}
	start = time.Now()
	published, err := c.bridgeAdmissionReader().bridgeTargetPublished(ctx, refs.ContainerID, target)
	publicationElapsed = time.Since(start)
	if err != nil {
		return "", workerCheckFailure("published_target", err)
	}
	if !published {
		return "", &environment.WorkerCheckError{Stage: "published_target", Reason: "withdrawn_or_changed", Err: errBridgePodChanged}
	}
	if latest := uid(); latest != target.PodUID {
		if latest != "" {
			return "", workerCheckFailure("pod_after_probe", environment.ErrBridgeTargetChanged)
		}
		return "", workerCheckFailure("pod_after_probe", errBridgePodChanged)
	}
	return target.PodUID, nil
}

func (c *Client) readBridgeAdmissionEvidence(ctx context.Context, spec environment.WorkerSpec, refs environment.ObjectRefs, runtimeUID string) (*bridgeTarget, error) {
	start := time.Now()
	var preflightElapsed time.Duration
	defer func() {
		if preflightElapsed == 0 {
			preflightElapsed = time.Since(start)
		}
		slog.DebugContext(ctx, "Paseo bridge preflight timing", "pod_service_leaf", preflightElapsed)
	}()
	pod, err := c.currentBridgePod(ctx, spec, refs)
	if err != nil {
		return nil, workerCheckFailure("pod_before_probe", err)
	}
	if pod.UID != "" && pod.UID != runtimeUID {
		return nil, workerCheckFailure("pod_before_probe", environment.ErrBridgeTargetChanged)
	}
	if pod.UID == "" || !pod.Ready || !pod.Initialized {
		return nil, workerCheckFailure("pod_before_probe", errBridgePodChanged)
	}
	dns, err := c.bridgeServiceDNS(ctx, refs)
	if err != nil {
		return nil, workerCheckFailure("service_before_probe", err)
	}
	sec, err := c.bridgeSecret(ctx, refs)
	if err != nil {
		return nil, workerCheckFailure("leaf_secret", err)
	}
	if sec == nil || sec.Annotations[bridgePodUIDKey] != pod.UID {
		return nil, workerCheckFailure("leaf_secret", errBridgePodChanged)
	}
	leaf, err := c.bridge.projectedLeaf(sec, pod.UID, dns)
	if err != nil {
		return nil, workerCheckFailure("leaf_secret", err)
	}
	preflightElapsed = time.Since(start)
	target := targetForPod(pod.UID, dns)
	if _, err := c.verifyBridgeTargetEvidence(ctx, spec, refs, target, leaf); err != nil {
		return nil, err
	}
	return target, nil
}

func (c *Client) bridgeTargetPublished(ctx context.Context, id string, target *bridgeTarget) (bool, error) {
	cm, err := c.clientset.CoreV1().ConfigMaps(c.namespace).Get(ctx, bridgeTargetConfigMap, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read Central target ConfigMap: %w", err)
	}
	if err := verifyOwnership("Central target ConfigMap", cm.Name, cm.Labels, targetConfigLabels()); err != nil {
		return false, err
	}
	return cm.Data[id+".json"] == bridgeTargetJSON(target), nil
}

// VerifyPaseoHistoryTarget rechecks the published generation and its live Pod.
// History is read from CP storage, so it does not need a fresh execution lease.
func (c *Client) VerifyPaseoHistoryTarget(ctx context.Context, id string, stored environment.K8sRefs, uid string) error {
	if !stored.Complete || stored.Deployment == "" || stored.Service == "" || !bridgePodUIDPattern.MatchString(uid) {
		return environment.ErrInvalidSpec
	}
	refs := environment.ObjectRefs{Namespace: c.namespace, ContainerID: id, Deployment: stored.Deployment, Service: stored.Service}
	dns := refs.Service + "." + c.namespace + ".svc.cluster.local"
	reader := c.bridgeReader()
	published, err := reader.bridgeTargetPublished(ctx, id, targetForPod(uid, dns))
	if err != nil {
		return workerCheckFailure("published_target", err)
	}
	if !published {
		return environment.ErrBridgeTargetChanged
	}
	// Kubernetes assigns Pod UIDs and never reuses them across replacements.
	pods, err := reader.clientset.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: LabelWorker + "=" + refs.Deployment})
	if err != nil {
		return workerCheckFailure("history_pod", err)
	}
	if len(pods.Items) != 1 || string(pods.Items[0].UID) != uid {
		return environment.ErrBridgeTargetChanged
	}
	pod := &pods.Items[0]
	if err := verifyOwnership("history Pod", pod.Name, pod.Labels, bridgeWorkerLabels(refs)); err != nil {
		return workerCheckFailure("history_pod", err)
	}
	if pod.DeletionTimestamp != nil || !podIsReady(pod) {
		return environment.ErrBridgeTargetChanged
	}
	return nil
}
