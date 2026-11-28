package k8s

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/paseo"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const paseoLinkVolume = "paseo-link"
const paseoLinkDir = "/etc/paseo-link"

func paseoLinkSecretName(id string) string { return id + "-paseo-link" }

type paseoLinkIssuer struct {
	ca            *x509.Certificate
	caKey         any
	roots         *x509.CertPool
	clientTrust   []byte
	maintenanceCA []byte
}

// ConfigurePaseoLink supplies independent worker-server and central-client trust.
func (c *Client) ConfigurePaseoLink(workerCA, workerCAKey, centralClientCA []byte) error {
	pair, err := tls.X509KeyPair(workerCA, workerCAKey)
	if err != nil || pair.Leaf == nil || !pair.Leaf.IsCA || pair.Leaf.KeyUsage&x509.KeyUsageCertSign == 0 ||
		time.Now().Before(pair.Leaf.NotBefore) || !time.Now().Before(pair.Leaf.NotAfter) {
		return fmt.Errorf("invalid Paseo worker endpoint issuer: %w", environment.ErrInvalidSpec)
	}
	centralRoot, rest := pem.Decode(centralClientCA)
	if centralRoot == nil || centralRoot.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return fmt.Errorf("missing Paseo central client trust: %w", environment.ErrInvalidSpec)
	}
	clientCA, err := x509.ParseCertificate(centralRoot.Bytes)
	if err != nil || !clientCA.IsCA || clientCA.KeyUsage&x509.KeyUsageCertSign == 0 || time.Now().Before(clientCA.NotBefore) || !time.Now().Before(clientCA.NotAfter) || bytes.Equal(pair.Leaf.Raw, clientCA.Raw) {
		return fmt.Errorf("invalid or shared Paseo central client trust: %w", environment.ErrInvalidSpec)
	}
	roots := x509.NewCertPool()
	roots.AddCert(pair.Leaf)
	c.paseoIssuer = &paseoLinkIssuer{ca: pair.Leaf, caKey: pair.PrivateKey, roots: roots, clientTrust: centralClientCA}
	return nil
}

func (c *Client) ConfigurePaseoMaintenanceTrust(ca []byte) error {
	if c.paseoIssuer == nil || !x509.NewCertPool().AppendCertsFromPEM(ca) {
		return fmt.Errorf("invalid Paseo maintenance CA: %w", environment.ErrInvalidSpec)
	}
	c.paseoIssuer.maintenanceCA = ca
	return nil
}

func (c *Client) ensurePaseoLinkSecret(ctx context.Context, spec environment.WorkerSpec, bundle *renderedBundle) error {
	if spec.PaseoLinkVersion == "" {
		return nil
	}
	issuer := c.paseoIssuer
	if issuer == nil {
		return fmt.Errorf("Paseo worker endpoint issuer not configured: %w", environment.ErrInvalidSpec)
	}
	name := paseoLinkSecretName(spec.ContainerID)
	dns := paseo.ServiceDNS(bundle.Service.Name, c.namespace)
	secrets := c.clientset.CoreV1().Secrets(c.namespace)
	secret, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		public, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return fmt.Errorf("generate Paseo worker TLS key: %w", err)
		}
		now := time.Now()
		cert := &x509.Certificate{Subject: pkix.Name{CommonName: dns}, DNSNames: []string{dns},
			NotBefore: now.Add(-time.Minute), NotAfter: minTime(now.AddDate(1, 0, 0), issuer.ca.NotAfter),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		signed, err := x509.CreateCertificate(rand.Reader, cert, issuer.ca, public, issuer.caKey)
		if err != nil {
			return fmt.Errorf("issue Paseo worker TLS certificate: %w", err)
		}
		key, err := x509.MarshalPKCS8PrivateKey(private)
		if err != nil {
			return fmt.Errorf("encode Paseo worker TLS key: %w", err)
		}
		immutable := true
		data := map[string][]byte{"tls.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: signed}),
			"tls.key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), "central-client-ca.crt": issuer.clientTrust}
		if len(issuer.maintenanceCA) > 0 {
			data["maintenance-ca.crt"] = issuer.maintenanceCA
		}
		secret, err = secrets.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: c.namespace, Labels: bundle.Service.Labels}, Immutable: &immutable,
			Data: data}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			secret, err = secrets.Get(ctx, name, metav1.GetOptions{})
		}
		if err != nil {
			return fmt.Errorf("create Paseo worker link Secret: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("read Paseo worker link Secret: %w", err)
	}
	_, err = issuer.validateSecret(dns, secret, bundle.Service.Labels)
	return err
}

func (c *Client) ReadPaseoExecutionFingerprint(ctx context.Context, id, deployment string) (string, error) {
	if c.paseoIssuer == nil {
		return "", environment.ErrInvalidSpec
	}
	secret, err := c.clientset.CoreV1().Secrets(c.namespace).Get(ctx, paseoLinkSecretName(id), metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("read Paseo worker link Secret: %w", classifyRetainedError("Paseo link Secret", err))
	}
	ownership := map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: id, LabelWorker: deployment}
	leaf, err := c.paseoIssuer.validateSecret(paseo.ServiceDNS(id, c.namespace), secret, ownership)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(leaf.Raw)
	return strings.ReplaceAll(fmt.Sprintf("% X", digest[:]), " ", ":"), nil
}

func (issuer *paseoLinkIssuer) validateSecret(dns string, secret *corev1.Secret, ownership map[string]string) (*x509.Certificate, error) {
	if err := verifyOwnership("Paseo link Secret", secret.Name, secret.Labels, ownership); err != nil {
		return nil, err
	}
	if secret.Immutable == nil || !*secret.Immutable || !bytes.Equal(issuer.clientTrust, secret.Data["central-client-ca.crt"]) || !bytes.Equal(issuer.maintenanceCA, secret.Data["maintenance-ca.crt"]) {
		return nil, fmt.Errorf("Paseo worker link Secret trust differs: %w", environment.ErrSpecDrift)
	}
	pair, err := tls.X509KeyPair(secret.Data["tls.crt"], secret.Data["tls.key"])
	if err != nil || pair.Leaf == nil || pair.Leaf.IsCA || !slices.Equal(pair.Leaf.DNSNames, []string{dns}) || len(pair.Leaf.IPAddresses) != 0 ||
		!slices.Equal(pair.Leaf.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}) {
		return nil, fmt.Errorf("invalid Paseo worker endpoint certificate: %w", environment.ErrSpecDrift)
	}
	if _, err := pair.Leaf.Verify(x509.VerifyOptions{Roots: issuer.roots, DNSName: dns}); err != nil {
		return nil, fmt.Errorf("untrusted Paseo worker endpoint certificate: %w", environment.ErrSpecDrift)
	}
	return pair.Leaf, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
