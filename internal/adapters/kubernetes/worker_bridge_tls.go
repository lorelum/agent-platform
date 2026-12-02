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
	"net/url"
	"slices"
	"time"

	"github.com/lorelum/agent-platform/internal/environment"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	bridgeIdentity  = "spiffe://agent-platform/worker-bridge/"
	bridgeLeafTTL   = 7 * 24 * time.Hour
	bridgeRenewal   = 24 * time.Hour
	bridgePodUIDKey = "agentplatform.io/bridge-pod-uid"
)

// WorkerBridgeTLSRefs names two namespace Secrets, both read only by CP.
// ProbeSecret has its own client leaf/key and the Central client CA in ca.crt.
type WorkerBridgeTLSRefs struct {
	WorkerCASecret string
	ProbeSecret    string
}

type bridgeTrust struct {
	issuer      *x509.Certificate
	signer      crypto.Signer
	workerRoots *x509.CertPool
	clientRoots *x509.CertPool
	clientCAPEM []byte
	probe       tls.Certificate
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
	clientCA, rest := pem.Decode(probe.Data["ca.crt"])
	if clientCA == nil || clientCA.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return fmt.Errorf("expected a single Central client CA certificate: %w", environment.ErrInvalidSpec)
	}
	root, err := x509.ParseCertificate(clientCA.Bytes)
	if err != nil || !root.IsCA || root.CheckSignatureFrom(root) != nil || bytes.Equal(root.RawSubjectPublicKeyInfo, issuer.Leaf.RawSubjectPublicKeyInfo) {
		return fmt.Errorf("invalid or shared Central client CA: %w", environment.ErrInvalidSpec)
	}
	pair, err := tls.X509KeyPair(probe.Data[corev1.TLSCertKey], probe.Data[corev1.TLSPrivateKeyKey])
	if err != nil || len(pair.Certificate) != 1 || !hasBridgeIdentity(pair.Leaf, bridgeIdentity+"central", x509.ExtKeyUsageClientAuth) {
		return fmt.Errorf("invalid bridge mTLS probe key pair or identity: %w", environment.ErrInvalidSpec)
	}
	trust := &bridgeTrust{
		issuer: issuer.Leaf, signer: signer, workerRoots: x509.NewCertPool(), clientRoots: x509.NewCertPool(),
		clientCAPEM: probe.Data["ca.crt"], probe: pair,
	}
	trust.workerRoots.AddCert(issuer.Leaf)
	trust.clientRoots.AddCert(root)
	if err := trust.canIssue(time.Now()); err != nil {
		return err
	}
	if err := trust.checkProbe(time.Now()); err != nil {
		return err
	}
	c.bridge = trust
	return nil
}

func (t *bridgeTrust) checkProbe(now time.Time) error {
	if _, err := t.probe.Leaf.Verify(x509.VerifyOptions{Roots: t.clientRoots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return fmt.Errorf("bridge probe certificate verification: %w", err)
	}
	return nil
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
		bridgeCertKey:    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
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
	if name := spec.Bridge.OMPAssetsConfigMap; name != "" {
		cm, err := c.clientset.CoreV1().ConfigMaps(c.namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("get immutable bridge OMP assets: %w", err)
		}
		if cm.Immutable == nil || !*cm.Immutable || cm.Data[bridgeOMPAsset] == "" {
			return fmt.Errorf("bridge OMP asset ConfigMap must contain the immutable extension: %w", environment.ErrInvalidSpec)
		}
	}
	return nil
}
