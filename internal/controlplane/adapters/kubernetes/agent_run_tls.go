package k8s

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// runProbe keeps throttling for Run discovery separate from lifecycle work.
func (c *Client) runProbe() *Client {
	if c.runReads == nil {
		return c // Injected clientsets share one fake.
	}
	return &Client{clientset: c.runReads, namespace: c.namespace}
}

// AgentRunEndpoint uses the resident's private Service and certifies the exact
// Pod serving it. It does not depend on Central publication or a Central probe.
func (c *Client) AgentRunEndpoint(ctx context.Context, id string, stored environment.K8sRefs, expectedUID string) (uid, endpoint string, transport http.RoundTripper, err error) {
	if c.bridge == nil || !stored.Complete || stored.Combination == nil || stored.Service == "" || stored.Deployment == "" {
		return "", "", nil, environment.ErrInvalidSpec
	}
	refs := environment.ObjectRefs{Namespace: c.namespace, ContainerID: id, Deployment: stored.Deployment, Service: stored.Service}
	probe := c.runProbe()
	var obs environment.ResidentObservation
	var dns string
	var sec *corev1.Secret
	checks, probeCtx := errgroup.WithContext(ctx)
	checks.Go(func() error {
		var err error
		obs, err = probe.observeResident(probeCtx, id, refs, stored.Combination, nil, true)
		return err
	})
	checks.Go(func() error {
		var err error
		dns, err = probe.bridgeServiceDNS(probeCtx, refs)
		return err
	})
	checks.Go(func() error {
		var err error
		sec, err = probe.bridgeSecret(probeCtx, refs)
		return err
	})
	if err := checks.Wait(); err != nil {
		return "", "", nil, err
	}
	if expectedUID != "" && len(obs.Pods) == 1 && obs.Pods[0].UID != expectedUID {
		return "", "", nil, environment.ErrBridgeTargetChanged
	}
	if !obs.TemplateMatches || obs.DesiredReplicas != 1 || len(obs.Pods) != 1 {
		return "", "", nil, environment.ErrRuntimeUnavailable
	}
	pod := obs.Pods[0]
	if !pod.Target || !pod.Ready || !pod.Initialized || pod.Terminating || !bridgePodUIDPattern.MatchString(pod.UID) {
		return "", "", nil, environment.ErrRuntimeUnavailable
	}
	if sec == nil || sec.Annotations[bridgePodUIDKey] != pod.UID {
		return "", "", nil, environment.ErrRuntimeUnavailable
	}
	leaf, err := c.bridge.projectedLeaf(sec, pod.UID, dns)
	if err != nil {
		return "", "", nil, err
	}
	return pod.UID, "https://" + net.JoinHostPort(dns, strconv.Itoa(bridgePort)), c.runTransport(pod.UID, dns, leaf), nil
}

func (c *Client) AgentRunPods(ctx context.Context, id string, stored environment.K8sRefs) (environment.ResidentObservation, error) {
	if !stored.Complete || stored.Combination == nil || stored.Deployment == "" {
		return environment.ResidentObservation{}, environment.ErrInvalidSpec
	}
	refs := environment.ObjectRefs{Namespace: c.namespace, ContainerID: id, Deployment: stored.Deployment, Service: stored.Service}
	return c.runProbe().observeResident(ctx, id, refs, stored.Combination, nil, true)
}

// AgentRunVolumeUID distinguishes retained state from a PVC recreated under the same name.
func (c *Client) AgentRunVolumeUID(ctx context.Context, id string, refs environment.K8sRefs) (string, error) {
	name := refs.VolumeClaims["omp-state"]
	if name == "" {
		return "", nil
	}
	pvc, err := c.runProbe().clientset.CoreV1().PersistentVolumeClaims(c.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get Agent Run state PVC: %w", err)
	}
	if err := verifyOwnership("pvc", name, pvc.Labels, map[string]string{
		LabelManagedBy: ManagedByValue, LabelContainerID: id, LabelWorker: refs.Deployment,
	}); err != nil {
		return "", err
	}
	return string(pvc.UID), nil
}

func (c *Client) runTransport(uid, dns string, leaf *x509.Certificate) *http.Transport {
	// This Transport is scoped to one verified target lookup. Reuse the
	// connection for its HEAD and Start, never across target lookups.
	return &http.Transport{MaxIdleConnsPerHost: 1, IdleConnTimeout: 5 * time.Second, DialContext: c.bridgeDial, TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS13, RootCAs: c.bridge.workerRoots, ServerName: dns,
		GetClientCertificate: c.bridge.runClientCertificate,
		VerifyConnection: func(state tls.ConnectionState) error {
			cert := state.PeerCertificates[0]
			if !hasBridgeIdentity(cert, bridgeIdentity+"worker/"+uid, x509.ExtKeyUsageServerAuth) || !bytes.Equal(cert.Raw, leaf.Raw) {
				return errBridgePodChanged
			}
			return nil
		},
	}}
}

func (t *bridgeTrust) runClientCertificate(request *tls.CertificateRequestInfo) (*tls.Certificate, error) {
	t.runMu.Lock()
	defer t.runMu.Unlock()
	now := time.Now()
	if t.runLeaf != nil && t.runLeaf.Leaf.NotAfter.After(now.Add(5*time.Minute)) && !now.Before(t.runLeaf.Leaf.NotBefore) {
		return t.runLeaf, request.SupportsCertificate(t.runLeaf)
	}
	if now.Before(t.issuer.NotBefore) || !t.issuer.NotAfter.After(now.Add(5*time.Minute)) {
		return nil, fmt.Errorf("Worker CA outside Agent Run signing window: %w", environment.ErrInvalidSpec)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate Agent Run client key: %w", err)
	}
	identity, _ := url.Parse(wire.RunIdentity)
	tmpl := &x509.Certificate{
		NotBefore: now, NotAfter: minTime(now.Add(time.Hour), t.issuer.NotAfter),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, URIs: []*url.URL{identity},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, t.issuer, key.Public(), t.signer)
	if err != nil {
		return nil, fmt.Errorf("sign Agent Run client certificate: %w", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("parse Agent Run client certificate: %w", err)
	}
	t.runLeaf = &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
	return t.runLeaf, request.SupportsCertificate(t.runLeaf)
}
