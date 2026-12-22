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
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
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
		pod, cert, _, err := c.prepareBridgePod(ctx, spec, refs)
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
	return c.setBridgeTarget(ctx, containerID, nil, nil)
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

func shouldWithdrawBridgeTarget(err error) bool {
	if err == nil {
		return false
	}
	var certError *tls.CertificateVerificationError
	var invalidCert x509.CertificateInvalidError
	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	switch {
	case errors.Is(err, environment.ErrBridgeTargetChanged),
		errors.Is(err, errBridgePodChanged),
		errors.Is(err, environment.ErrObjectNotFound),
		apierrors.IsNotFound(err),
		errors.Is(err, environment.ErrSpecDrift),
		errors.Is(err, environment.ErrConflict),
		errors.Is(err, environment.ErrInvalidSpec),
		errors.Is(err, environment.ErrImagePullBackoff),
		apierrors.IsUnauthorized(err),
		apierrors.IsForbidden(err),
		errors.As(err, &certError),
		errors.As(err, &invalidCert),
		errors.As(err, &unknownAuth),
		errors.As(err, &hostErr):
		return true
	default:
		return false
	}
}

func (c *Client) lockBridgePublication(ctx context.Context) (func(), error) {
	c.bridgeWriteOnce.Do(func() { c.bridgeWriteSem = make(chan struct{}, 1) })
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case c.bridgeWriteSem <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-c.bridgeWriteSem
			return nil, err
		}
		return func() { <-c.bridgeWriteSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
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

func (c *Client) prepareBridgePod(ctx context.Context, spec environment.WorkerSpec, refs environment.ObjectRefs) (environment.ResidentPod, *x509.Certificate, string, error) {
	var empty environment.ResidentPod
	if c.bridge == nil || spec.Bridge == nil || spec.ContainerID != refs.ContainerID {
		return empty, nil, "", fmt.Errorf("bridge Worker binding or trust unavailable: %w", environment.ErrInvalidSpec)
	}
	reader := c.bridgeReader()
	pod, err := reader.currentBridgePod(ctx, spec, refs)
	if err != nil || pod.UID == "" {
		return empty, nil, "", err
	}
	if pod.Failure == "image_pull_failed" {
		return pod, nil, "", environment.ErrImagePullBackoff
	}
	dns, err := reader.bridgeServiceDNS(ctx, refs)
	if err != nil {
		return pod, nil, "", err
	}
	sec, err := reader.bridgeSecret(ctx, refs)
	if err != nil {
		return pod, nil, "", err
	}
	if sec != nil && sec.Annotations[bridgePodUIDKey] == pod.UID {
		leaf, err := c.bridge.projectedLeaf(sec, pod.UID, dns)
		return pod, leaf, dns, err
	}
	if err := c.setBridgeTarget(ctx, refs.ContainerID, nil, nil); err != nil {
		return pod, nil, "", err
	}
	// A new leaf must be issued before Ready and only for the current Pod. A
	// Ready Pod with missing or mismatched delivery needs explicit replacement.
	data, err := c.bridge.issue(pod.UID, dns, time.Now())
	if err != nil {
		return pod, nil, "", err
	}
	latest, err := reader.currentBridgePod(ctx, spec, refs)
	if err != nil {
		return pod, nil, "", err
	}
	if latest.UID != pod.UID || latest.Name != pod.Name {
		return pod, nil, "", errBridgePodChanged
	}
	if latest.Ready {
		return latest, nil, "", fmt.Errorf("replace ready bridge Worker with missing or mismatched leaf: %w", environment.ErrSpecDrift)
	}
	secrets := c.clientset.CoreV1().Secrets(c.namespace)
	if sec == nil {
		sec, err = secrets.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: bridgeSecretName(refs.ContainerID), Labels: bridgeWorkerLabels(refs), Annotations: map[string]string{bridgePodUIDKey: pod.UID},
		}, Data: data}, metav1.CreateOptions{})
	} else {
		if sec.Annotations[bridgePodUIDKey] == "" {
			return latest, nil, "", fmt.Errorf("bridge Secret has no issuing Pod UID: %w", environment.ErrSpecDrift)
		}
		sec.Data = data
		sec.Annotations[bridgePodUIDKey] = pod.UID
		sec, err = secrets.Update(ctx, sec, metav1.UpdateOptions{})
	}
	if err != nil {
		// Do not propagate a Secret write's server-side validation detail to logs.
		if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
			return latest, nil, "", errBridgePodChanged
		}
		return latest, nil, "", fmt.Errorf("store bridge Worker leaf Secret failed (%s): %w", apierrors.ReasonForError(err), environment.ErrOperatorUnavailable)
	}
	leaf, err := c.bridge.projectedLeaf(sec, pod.UID, dns)
	return latest, leaf, dns, err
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

// Each write changes one key. Process-local serialization eliminates in-process
// ConfigMap resourceVersion contention without holding the write lock across
// mTLS probes or retry sleeps; external conflicts retry with bounded backoff.
func (c *Client) setBridgeTarget(ctx context.Context, id string, target *bridgeTarget, verify func() error) error {
	return c.writeBridgePublicationWithFreshness(ctx, id, bridgeTargetJSON(target), verify, nil)
}

func (c *Client) publishBridgeTarget(ctx context.Context, id string, target *bridgeTarget, verify, confirmFresh func() error) error {
	return c.writeBridgePublicationWithFreshness(ctx, id, bridgeTargetJSON(target), verify, confirmFresh)
}

// Empty value forgets a permanently purged Worker; Release retains its withdrawn target.
func (c *Client) writeBridgePublication(ctx context.Context, id, value string, verify func() error) error {
	return c.writeBridgePublicationWithFreshness(ctx, id, value, verify, nil)
}

func (c *Client) writeBridgePublicationWithFreshness(ctx context.Context, id, value string, verify, confirmFresh func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	maps := c.clientset.CoreV1().ConfigMaps(c.namespace)
	readMaps := maps
	if verify != nil {
		readMaps = c.bridgeReader().clientset.CoreV1().ConfigMaps(c.namespace)
	}
	key := id + ".json"
	deadline := time.Now().Add(bridgeWriteRetryWindow)
	backoff := bridgeWriteInitialBackoff
	var lastErr error
	for attempt := 0; attempt < bridgeWriteMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if verify != nil {
			if err := verify(); err != nil {
				return err
			}
		}
		err := c.writeBridgePublicationOnce(ctx, readMaps, maps, key, value, confirmFresh)
		if err == nil {
			return nil
		}
		if !(apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)) {
			return err
		}
		lastErr = err
		if attempt+1 >= bridgeWriteMaxAttempts {
			break
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		wait := min(backoff, remaining)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff = min(backoff*2, bridgeWriteMaxBackoff)
	}
	return lastErr
}

func (c *Client) writeBridgePublicationOnce(ctx context.Context, readMaps, maps corev1client.ConfigMapInterface, key, value string, confirmFresh func() error) error {
	unlock, err := c.lockBridgePublication(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	cm, err := readMaps.Get(ctx, bridgeTargetConfigMap, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if value == "" {
			return nil
		}
		if confirmFresh != nil {
			if err := confirmFresh(); err != nil {
				return err
			}
		}
		_, err := maps.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: bridgeTargetConfigMap, Labels: targetConfigLabels()}, Data: map[string]string{key: value}}, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	if err := verifyOwnership("Central target ConfigMap", cm.Name, cm.Labels, targetConfigLabels()); err != nil {
		return err
	}
	if cm.Data[key] == value {
		return nil
	}
	if confirmFresh != nil {
		if err := confirmFresh(); err != nil {
			return err
		}
	}
	if value == "" {
		delete(cm.Data, key)
	} else {
		if cm.Data == nil {
			cm.Data = make(map[string]string, 1)
		}
		cm.Data[key] = value
	}
	_, err = maps.Update(ctx, cm, metav1.UpdateOptions{})
	return err
}

func (c *Client) probeWorker(ctx context.Context, target *bridgeTarget, leaf *x509.Certificate, dial func(context.Context, string, string) (net.Conn, error)) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	probe, err := c.probeCertificate(ctx)
	if err != nil {
		return err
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
		return err
	}
	// TLS 1.3 clients can return from handshake before the server has accepted
	// their certificate. Require an HTTP response on that authenticated channel.
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return fmt.Errorf("verify private bridge endpoint: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("unexpected authenticated bridge probe status %d", resp.StatusCode)
	}
	return nil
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

func (c *Client) verifyBridgeTargetEvidence(ctx context.Context, spec environment.WorkerSpec, refs environment.ObjectRefs, target *bridgeTarget, leaf *x509.Certificate) error {
	start := time.Now()
	err := c.probeWorker(ctx, target, leaf, c.bridgeDial)
	tlsElapsed := time.Since(start)
	var serviceElapsed, podElapsed time.Duration
	defer func() {
		slog.DebugContext(ctx, "Paseo bridge probe timing", "tls", tlsElapsed, "service_after_probe", serviceElapsed, "pod_after_probe", podElapsed)
	}()
	if err != nil {
		return workerCheckFailure("tls_probe", err)
	}
	start = time.Now()
	latestDNS, err := c.bridgeServiceDNS(ctx, refs)
	serviceElapsed = time.Since(start)
	if err != nil {
		return workerCheckFailure("service_after_probe", err)
	}
	if latestDNS != target.TLSServerName {
		return workerCheckFailure("service_after_probe", errBridgePodChanged)
	}
	start = time.Now()
	latest, err := c.currentBridgePod(ctx, spec, refs)
	podElapsed = time.Since(start)
	if err != nil {
		return workerCheckFailure("pod_after_probe", err)
	}
	if latest.UID != "" && latest.UID != target.PodUID {
		return workerCheckFailure("pod_after_probe", environment.ErrBridgeTargetChanged)
	}
	if latest.UID == "" || !latest.Ready || !latest.Initialized {
		return workerCheckFailure("pod_after_probe", errBridgePodChanged)
	}
	return nil
}

func (c *Client) confirmBridgePodFresh(ctx context.Context, refs environment.ObjectRefs, expectedUID string) error {
	pods, err := c.clientset.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: LabelWorker + "=" + refs.Deployment})
	if err != nil {
		return workerCheckFailure("pod_after_probe", err)
	}
	if len(pods.Items) != 1 {
		return workerCheckFailure("pod_after_probe", errBridgePodChanged)
	}
	live := &pods.Items[0]
	if string(live.UID) != expectedUID {
		return workerCheckFailure("pod_after_probe", environment.ErrBridgeTargetChanged)
	}
	if err := verifyOwnership("bridge Worker Pod", live.Name, live.Labels, bridgeWorkerLabels(refs)); err != nil {
		return workerCheckFailure("pod_after_probe", err)
	}
	if live.DeletionTimestamp != nil || !podIsReady(live) {
		return workerCheckFailure("pod_after_probe", errBridgePodChanged)
	}
	return nil
}

// SyncBridgeTarget is called under the per-container lifecycle lock.
func (c *Client) SyncBridgeTarget(ctx context.Context, spec environment.WorkerSpec, refs environment.ObjectRefs, uid func() string) error {
	pod, leaf, dns, err := c.prepareBridgePod(ctx, spec, refs)
	if err == nil && leaf != nil && !leaf.NotAfter.After(time.Now().Add(bridgeRenewal)) {
		// The bridge loads its leaf once. Replace the Pod (including the key)
		// under Recreate rather than hot-writing credentials to a running UID.
		if err = c.bridge.canIssue(time.Now()); err == nil {
			return c.Restart(ctx, refs)
		}
	}
	if err == nil && leaf != nil && pod.UID != "" && pod.Ready && pod.Initialized && uid() == pod.UID {
		target := targetForPod(pod.UID, dns)
		reader := c.bridgeReader()
		verify := func() error {
			if err := reader.verifyBridgeTargetEvidence(ctx, spec, refs, target, leaf); err != nil {
				return err
			}
			if uid() != pod.UID {
				return workerCheckFailure("pod_after_probe", errBridgePodChanged)
			}
			return nil
		}
		confirmFresh := func() error {
			if uid() != pod.UID {
				return workerCheckFailure("pod_after_probe", errBridgePodChanged)
			}
			return reader.confirmBridgePodFresh(ctx, refs, pod.UID)
		}
		err = c.publishBridgeTarget(ctx, refs.ContainerID, target, verify, confirmFresh)
		if err == nil {
			return nil
		}
		if ctx.Err() == nil && shouldWithdrawBridgeTarget(err) {
			return errors.Join(err, c.setBridgeTarget(ctx, refs.ContainerID, nil, nil))
		}
		return err
	}
	if ctx.Err() != nil {
		if err != nil {
			return err
		}
		return ctx.Err()
	}
	// Combined-error priority: definitive invalidation evidence already
	// observed in this pass (missing/unready/uninitialized Pod, mismatched
	// WorkerOps UID, or non-transient error) still withdraws the target even if
	// a later read hit a transient error. Transient observation failures alone
	// preserve the previously published target.
	definitiveInvalid := false
	if err == nil {
		definitiveInvalid = pod.UID == "" || !pod.Ready || !pod.Initialized || uid() != pod.UID
	} else {
		definitiveInvalid = shouldWithdrawBridgeTarget(err) ||
			(pod.UID != "" && (!pod.Ready || !pod.Initialized || uid() != pod.UID))
	}
	if definitiveInvalid {
		return errors.Join(err, c.setBridgeTarget(ctx, refs.ContainerID, nil, nil))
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
	if err := c.verifyBridgeTargetEvidence(ctx, spec, refs, target, leaf); err != nil {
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
