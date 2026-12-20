package k8s

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	bridgeIdentity            = "spiffe://agent-platform/worker-bridge/"
	bridgeLeafTTL             = 90 * 24 * time.Hour
	bridgeRenewal             = 24 * time.Hour
	bridgePodUIDKey           = "agentplatform.io/bridge-pod-uid"
	defaultProbeRefreshWindow = 30 * time.Second
	defaultProbeFailureWindow = 5 * time.Second
	defaultProbeReadTimeout   = 4 * time.Second
	probeReloadWarnBackoff    = 30 * time.Second
)

// WorkerBridgeTLSRefs names two namespace Secrets, both read only by CP.
// ProbeSecret has its own client leaf/key and the Central client CA in ca.crt.
type WorkerBridgeTLSRefs struct {
	WorkerCASecret string
	ProbeSecret    string
}

type probeRefreshFlight struct {
	done chan struct{}
	cert *tls.Certificate
	err  error
}

type bridgeTrust struct {
	issuer      *x509.Certificate
	signer      crypto.Signer
	workerRoots *x509.CertPool
	clientCA    *x509.Certificate
	clientRoots *x509.CertPool
	clientCAPEM []byte
	probeSecret string

	probeMu              sync.Mutex
	probe                *tls.Certificate
	probeNextRefresh     time.Time
	probeLastErr         error
	probeFlight          *probeRefreshFlight
	probeRefreshInterval time.Duration
	probeFailureCooldown time.Duration
	probeReadTimeout     time.Duration
	probeLastWarnKey     string
	probeLastWarnAt      time.Time
	now                  func() time.Time
	logger               *slog.Logger

	runMu   sync.Mutex
	runLeaf *tls.Certificate
}

// ConfigureWorkerBridge loads the fixed trust material at CP startup.
func (c *Client) ConfigureWorkerBridge(ctx context.Context, refs WorkerBridgeTLSRefs) error {
	if refs.WorkerCASecret == refs.ProbeSecret || len(validation.IsDNS1123Subdomain(refs.WorkerCASecret)) != 0 || len(validation.IsDNS1123Subdomain(refs.ProbeSecret)) != 0 {
		return fmt.Errorf("separate bridge CA and probe Secret references required: %w", environment.ErrInvalidSpec)
	}
	secrets := c.clientset.CoreV1().Secrets(c.namespace)
	ca, err := secrets.Get(ctx, refs.WorkerCASecret, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get bridge Worker signing CA: %w", err)
	}
	probe, err := secrets.Get(ctx, refs.ProbeSecret, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get bridge mTLS probe identity: %w", err)
	}
	issuer, err := tls.X509KeyPair(ca.Data[corev1.TLSCertKey], ca.Data[corev1.TLSPrivateKeyKey])
	if err != nil || len(issuer.Certificate) != 1 || !issuer.Leaf.IsCA || issuer.Leaf.KeyUsage&x509.KeyUsageCertSign == 0 || issuer.Leaf.CheckSignatureFrom(issuer.Leaf) != nil {
		return fmt.Errorf("invalid bridge Worker signing root or key pair: %w", environment.ErrInvalidSpec)
	}
	signer, ok := issuer.PrivateKey.(crypto.Signer)
	if !ok {
		return fmt.Errorf("invalid bridge Worker signing key: %w", environment.ErrInvalidSpec)
	}
	root, err := parseSingleCertificatePEM(probe.Data["ca.crt"])
	if err != nil || !root.IsCA || root.CheckSignatureFrom(root) != nil || bytes.Equal(root.RawSubjectPublicKeyInfo, issuer.Leaf.RawSubjectPublicKeyInfo) {
		return fmt.Errorf("invalid or shared Central client CA: %w", environment.ErrInvalidSpec)
	}
	now := time.Now()
	trust := &bridgeTrust{
		issuer:               issuer.Leaf,
		signer:               signer,
		workerRoots:          x509.NewCertPool(),
		clientCA:             root,
		clientRoots:          x509.NewCertPool(),
		clientCAPEM:          bytes.Clone(probe.Data["ca.crt"]),
		probeSecret:          refs.ProbeSecret,
		probeRefreshInterval: defaultProbeRefreshWindow,
		probeFailureCooldown: defaultProbeFailureWindow,
		probeReadTimeout:     defaultProbeReadTimeout,
		now:                  time.Now,
		logger:               slog.Default(),
	}
	trust.workerRoots.AddCert(issuer.Leaf)
	trust.clientRoots.AddCert(root)
	if err := trust.canIssue(now); err != nil {
		return err
	}
	pair, err := trust.validateProbeSecret(probe, now)
	if err != nil {
		return err
	}
	trust.probe = pair
	trust.probeNextRefresh = now.Add(trust.probeRefreshInterval)
	c.bridge = trust
	return nil
}

func parseSingleCertificatePEM(data []byte) (*x509.Certificate, error) {
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, fmt.Errorf("expected a single Central client CA certificate: %w", environment.ErrInvalidSpec)
	}
	return x509.ParseCertificate(block.Bytes)
}

func (t *bridgeTrust) validateProbeSecret(sec *corev1.Secret, now time.Time) (*tls.Certificate, error) {
	if sec == nil {
		return nil, fmt.Errorf("missing bridge mTLS probe Secret: %w", environment.ErrInvalidSpec)
	}
	root, err := parseSingleCertificatePEM(sec.Data["ca.crt"])
	if err != nil || t.clientCA == nil || !bytes.Equal(root.Raw, t.clientCA.Raw) {
		return nil, fmt.Errorf("bridge probe client CA must remain fixed: %w", environment.ErrInvalidSpec)
	}
	pair, err := tls.X509KeyPair(sec.Data[corev1.TLSCertKey], sec.Data[corev1.TLSPrivateKeyKey])
	if err != nil || len(pair.Certificate) != 1 || pair.Leaf == nil || !hasBridgeIdentity(pair.Leaf, bridgeIdentity+"central", x509.ExtKeyUsageClientAuth) {
		return nil, fmt.Errorf("invalid bridge mTLS probe key pair or identity: %w", environment.ErrInvalidSpec)
	}
	if err := t.verifyProbeLeaf(pair.Leaf, now); err != nil {
		return nil, err
	}
	return &pair, nil
}

func (t *bridgeTrust) verifyProbeLeaf(leaf *x509.Certificate, now time.Time) error {
	if leaf == nil {
		return fmt.Errorf("bridge probe certificate missing: %w", environment.ErrInvalidSpec)
	}
	if now.Before(leaf.NotBefore) || !leaf.NotAfter.After(now) {
		return fmt.Errorf("bridge probe certificate expired or not yet valid: %w", environment.ErrInvalidSpec)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: t.clientRoots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return fmt.Errorf("bridge probe certificate verification: %w", err)
	}
	return nil
}

func (t *bridgeTrust) probeValidAt(cert *tls.Certificate, now time.Time) bool {
	return cert != nil && t.verifyProbeLeaf(cert.Leaf, now) == nil
}

func (t *bridgeTrust) warnProbeReloadLocked(now time.Time, err error, keepingCurrent bool) {
	key := fmt.Sprintf("%t:%s", keepingCurrent, err.Error())
	if key == t.probeLastWarnKey && now.Sub(t.probeLastWarnAt) < probeReloadWarnBackoff {
		return
	}
	t.probeLastWarnKey = key
	t.probeLastWarnAt = now
	if keepingCurrent {
		t.logger.Warn("bridge probe TLS reload failed; keeping current valid certificate", "secret", t.probeSecret, "err", err)
		return
	}
	t.logger.Warn("bridge probe TLS certificate unavailable; rejecting probes", "secret", t.probeSecret, "err", err)
}

func (t *bridgeTrust) startProbeRefreshLocked(readSecret func(context.Context, string) (*corev1.Secret, error)) *probeRefreshFlight {
	flight := &probeRefreshFlight{done: make(chan struct{})}
	t.probeFlight = flight
	secretName := t.probeSecret
	timeout := t.probeReadTimeout
	go func() {
		refreshCtx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		sec, err := readSecret(refreshCtx, secretName)
		t.probeMu.Lock()
		doneAt := t.now()
		var next *tls.Certificate
		if err == nil {
			next, err = t.validateProbeSecret(sec, doneAt)
		}
		if err == nil {
			t.probe = next
			t.probeLastErr = nil
			t.probeNextRefresh = doneAt.Add(t.probeRefreshInterval)
			t.probeLastWarnKey = ""
			t.probeLastWarnAt = time.Time{}
			flight.cert = next
		} else {
			t.probeLastErr = err
			t.probeNextRefresh = doneAt.Add(t.probeFailureCooldown)
			if t.probeValidAt(t.probe, doneAt) {
				t.warnProbeReloadLocked(doneAt, err, true)
				flight.cert = t.probe
			} else {
				t.warnProbeReloadLocked(doneAt, err, false)
				flight.err = fmt.Errorf("bridge probe certificate unavailable: %w", err)
			}
		}
		if t.probeFlight == flight {
			t.probeFlight = nil
		}
		close(flight.done)
		t.probeMu.Unlock()
	}()
	return flight
}

func (t *bridgeTrust) currentProbe(ctx context.Context, readSecret func(context.Context, string) (*corev1.Secret, error)) (*tls.Certificate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t.probeMu.Lock()
	now := t.now()
	if t.probeValidAt(t.probe, now) {
		cert := t.probe
		if !now.Before(t.probeNextRefresh) && t.probeFlight == nil {
			t.startProbeRefreshLocked(readSecret)
		}
		t.probeMu.Unlock()
		return cert, nil
	}
	if now.Before(t.probeNextRefresh) && t.probeLastErr != nil {
		err := t.probeLastErr
		t.warnProbeReloadLocked(now, err, false)
		t.probeMu.Unlock()
		return nil, fmt.Errorf("bridge probe certificate unavailable: %w", err)
	}
	flight := t.probeFlight
	if flight == nil {
		flight = t.startProbeRefreshLocked(readSecret)
	}
	t.probeMu.Unlock()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-flight.done:
		if flight.err != nil {
			return nil, flight.err
		}
		if !t.probeValidAt(flight.cert, t.now()) {
			return nil, fmt.Errorf("bridge probe certificate expired: %w", environment.ErrInvalidSpec)
		}
		return flight.cert, nil
	}
}

func (c *Client) probeCertificate(ctx context.Context) (*tls.Certificate, error) {
	if c.bridge == nil {
		return nil, fmt.Errorf("bridge Worker trust not configured: %w", environment.ErrInvalidSpec)
	}
	reader := c.bridgeReader()
	return c.bridge.currentProbe(ctx, func(readCtx context.Context, name string) (*corev1.Secret, error) {
		return reader.clientset.CoreV1().Secrets(reader.namespace).Get(readCtx, name, metav1.GetOptions{})
	})
}

func (t *bridgeTrust) canIssue(now time.Time) error {
	if now.Before(t.issuer.NotBefore) || !t.issuer.NotAfter.After(now.Add(bridgeRenewal)) {
		return fmt.Errorf("rotate the bridge Worker CA before issuing replacement leaves: %w", environment.ErrInvalidSpec)
	}
	return nil
}

func hasBridgeIdentity(cert *x509.Certificate, identity string, usage x509.ExtKeyUsage) bool {
	return !cert.IsCA && len(cert.URIs) == 1 && cert.URIs[0].String() == identity && slices.Contains(cert.ExtKeyUsage, usage)
}

func (t *bridgeTrust) issue(uid, dns string, now time.Time) (map[string][]byte, error) {
	if err := t.canIssue(now); err != nil {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate bridge Worker key: %w", err)
	}
	identity := &url.URL{Scheme: "spiffe", Host: "agent-platform", Path: "/worker-bridge/worker/" + uid}
	notBefore := now.Add(-time.Minute)
	if notBefore.Before(t.issuer.NotBefore) {
		notBefore = t.issuer.NotBefore
	}
	leaf := &x509.Certificate{
		NotBefore: notBefore, NotAfter: minTime(now.Add(bridgeLeafTTL), t.issuer.NotAfter),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{dns}, URIs: []*url.URL{identity},
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, t.issuer, key.Public(), t.signer)
	if err != nil {
		return nil, fmt.Errorf("sign bridge Worker leaf: %w", err)
	}
	privateDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("encode bridge Worker key: %w", err)
	}
	return map[string][]byte{
		bridgeCertKey:    append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: t.issuer.Raw})...),
		bridgePrivateKey: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDER}),
		bridgeClientCA:   t.clientCAPEM,
	}, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func bridgeWorkerLabels(ref environment.ObjectRefs) map[string]string {
	return map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: ref.ContainerID, LabelWorker: ref.Deployment}
}

func (c *Client) bridgeSecret(ctx context.Context, refs environment.ObjectRefs) (*corev1.Secret, error) {
	name := bridgeSecretName(refs.ContainerID)
	sec, err := c.clientset.CoreV1().Secrets(c.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get bridge Worker leaf Secret: %w", err)
	}
	if err := verifyOwnership("bridge Worker leaf Secret", sec.Name, sec.Labels, bridgeWorkerLabels(refs)); err != nil {
		return nil, err
	}
	return sec, nil
}

func (c *Client) removeBridgeLeaf(ctx context.Context, refs environment.ObjectRefs) error {
	sec, err := c.bridgeSecret(ctx, refs)
	if err != nil || sec == nil {
		return err
	}
	if err := c.clientset.CoreV1().Secrets(c.namespace).Delete(ctx, sec.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &sec.UID, ResourceVersion: &sec.ResourceVersion}}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("remove bridge Worker leaf Secret: %w", err)
	}
	return nil
}

func (c *Client) validateBridgeSupply(ctx context.Context, spec environment.WorkerSpec) error {
	if spec.Bridge == nil {
		return nil
	}
	if c.bridge == nil {
		return fmt.Errorf("bridge Worker trust not configured: %w", environment.ErrInvalidSpec)
	}
	return nil
}
