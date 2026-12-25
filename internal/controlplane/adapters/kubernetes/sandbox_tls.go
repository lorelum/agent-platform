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
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	DefaultSandboxServerCASecret = "sandbox-server-ca"
	DefaultSandboxClientSecret   = "sandbox-cp-client"
	SandboxGatewayTokenSecretKey = "gateway-token"

	sandboxCARenewalMargin = 24 * time.Hour
	sandboxMaxLeafTTL      = 24 * time.Hour
	sandboxLeafGraceAfter  = time.Hour
	sandboxLeafClockSkew   = 2 * time.Minute
)

// SandboxTLSRefs names the two CP-namespace Secrets holding the dedicated Sandbox
// trust roots (isolated from Worker Bridge CAs and Secrets).
type SandboxTLSRefs struct {
	ServerCASecret string
	ClientSecret   string
}

type sandboxTrust struct {
	serverCA    *x509.Certificate
	serverKey   crypto.Signer
	serverRoots *x509.CertPool
	clientCA    *x509.Certificate
	clientCAPEM []byte
	cpLeaf      tls.Certificate
}

// ConfigureSandboxTLS loads the independent Sandbox CA and CP client mTLS
// credentials using the bounded Sandbox provision client (never resident lifecycle
// quota). Valid chains within the 24h CA renewal window still load so CP restarts
// can reconnect to live Sandboxes; new issuance is gated separately in issueInstanceSecretData.
func (a *SandboxAdapter) ConfigureSandboxTLS(ctx context.Context, refs SandboxTLSRefs) error {
	if refs.ServerCASecret == "" || refs.ClientSecret == "" || refs.ServerCASecret == refs.ClientSecret {
		return errors.New("sandbox TLS requires two distinct CP-namespace Secret names")
	}
	if len(validation.IsDNS1123Subdomain(refs.ServerCASecret)) != 0 || len(validation.IsDNS1123Subdomain(refs.ClientSecret)) != 0 {
		return errors.New("sandbox TLS Secret names must be valid DNS-1123 subdomains")
	}
	callCtx, cancel := a.withRequestTimeout(ctx)
	defer cancel()
	secrets := a.provisionClient.CoreV1().Secrets(a.cpNamespace)
	caSec, err := secrets.Get(callCtx, refs.ServerCASecret, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read sandbox server CA Secret: %w", err)
	}
	clientSec, err := secrets.Get(callCtx, refs.ClientSecret, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read sandbox CP client Secret: %w", err)
	}
	trust, err := parseSandboxTrustSecrets(caSec, clientSec, a.now())
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.trust = trust
	a.mu.Unlock()
	return nil
}

func parseSandboxTrustSecrets(caSec, clientSec *corev1.Secret, now time.Time) (*sandboxTrust, error) {
	if caSec == nil || clientSec == nil {
		return nil, errors.New("sandbox TLS Secrets must not be nil")
	}
	serverPair, err := tls.X509KeyPair(caSec.Data[corev1.TLSCertKey], caSec.Data[corev1.TLSPrivateKeyKey])
	if err != nil || len(serverPair.Certificate) != 1 || serverPair.Leaf == nil {
		return nil, errors.New("invalid sandbox server signing CA key pair")
	}
	serverCA := serverPair.Leaf
	if !serverCA.IsCA || serverCA.KeyUsage&x509.KeyUsageCertSign == 0 || serverCA.CheckSignatureFrom(serverCA) != nil {
		return nil, errors.New("sandbox server signing certificate must be a self-signed root CA")
	}
	if now.Before(serverCA.NotBefore) || !serverCA.NotAfter.After(now) {
		return nil, errors.New("sandbox server root CA is expired or not yet valid")
	}
	signer, ok := serverPair.PrivateKey.(crypto.Signer)
	if !ok {
		return nil, errors.New("sandbox server signing key does not implement crypto.Signer")
	}

	clientCA, err := parseSingleCertificatePEM(clientSec.Data["ca.crt"])
	if err != nil || !clientCA.IsCA || clientCA.CheckSignatureFrom(clientCA) != nil {
		return nil, errors.New("invalid sandbox client root CA")
	}
	if now.Before(clientCA.NotBefore) || !clientCA.NotAfter.After(now) {
		return nil, errors.New("sandbox client root CA is expired or not yet valid")
	}
	if bytes.Equal(clientCA.RawSubjectPublicKeyInfo, serverCA.RawSubjectPublicKeyInfo) {
		return nil, errors.New("sandbox server CA and client CA must use independent keys")
	}

	cpPair, err := tls.X509KeyPair(clientSec.Data[corev1.TLSCertKey], clientSec.Data[corev1.TLSPrivateKeyKey])
	if err != nil || len(cpPair.Certificate) != 1 || cpPair.Leaf == nil {
		return nil, errors.New("invalid sandbox CP client leaf key pair")
	}
	if err := daemonv1.VerifyPeerIdentity(cpPair.Leaf, daemonv1.CPClientSPIFFE, x509.ExtKeyUsageClientAuth); err != nil {
		return nil, fmt.Errorf("invalid sandbox CP client identity: %w", err)
	}
	clientRoots := x509.NewCertPool()
	clientRoots.AddCert(clientCA)
	if _, err := cpPair.Leaf.Verify(x509.VerifyOptions{
		Roots:       clientRoots,
		CurrentTime: now,
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		return nil, fmt.Errorf("verify sandbox CP client certificate: %w", err)
	}

	serverRoots := x509.NewCertPool()
	serverRoots.AddCert(serverCA)
	return &sandboxTrust{
		serverCA:    serverCA,
		serverKey:   signer,
		serverRoots: serverRoots,
		clientCA:    clientCA,
		clientCAPEM: bytes.Clone(clientSec.Data["ca.crt"]),
		cpLeaf:      cpPair,
	}, nil
}

// validateForIssuance verifies both root CAs and the CP client leaf can safely cover
// a newly requested Sandbox lifetime up to deadlineAt (separate from reconnect load).
func (t *sandboxTrust) validateForIssuance(deadlineAt, now time.Time) error {
	if now.Before(t.serverCA.NotBefore) || !t.serverCA.NotAfter.After(now.Add(sandboxCARenewalMargin)) || !t.serverCA.NotAfter.After(deadlineAt) {
		return errors.New("sandbox server CA within 24h renewal window or does not cover sandbox deadline")
	}
	if now.Before(t.clientCA.NotBefore) || !t.clientCA.NotAfter.After(deadlineAt) {
		return errors.New("sandbox client CA does not cover sandbox deadline")
	}
	if t.cpLeaf.Leaf == nil || now.Before(t.cpLeaf.Leaf.NotBefore) || !t.cpLeaf.Leaf.NotAfter.After(deadlineAt) {
		return errors.New("sandbox CP client leaf does not cover sandbox deadline")
	}
	return nil
}

// issueInstanceSecretData issues a dedicated per-sandbox server leaf signed by
// Sandbox Server Signing CA without requiring a pre-known Pod IP or Pod UID.
func (t *sandboxTrust) issueInstanceSecretData(sandboxID string, deadlineAt, now time.Time) (map[string][]byte, error) {
	if !daemonv1.IsValidSandboxID(sandboxID) {
		return nil, errors.New("invalid sandbox ID for certificate issuance")
	}
	if !deadlineAt.After(now) {
		return nil, errors.New("sandbox deadlineAt must be in the future")
	}
	if err := t.validateForIssuance(deadlineAt, now); err != nil {
		return nil, err
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate sandbox instance key: %w", err)
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return nil, fmt.Errorf("generate sandbox certificate serial: %w", err)
	}

	notBefore := now.Add(-sandboxLeafClockSkew)
	if notBefore.Before(t.serverCA.NotBefore) {
		notBefore = t.serverCA.NotBefore
	}
	notAfter := minTime(deadlineAt.Add(sandboxLeafGraceAfter), now.Add(sandboxMaxLeafTTL))
	notAfter = minTime(notAfter, t.serverCA.NotAfter)
	if !notAfter.After(now) {
		return nil, errors.New("computed sandbox leaf expiry is not in the future")
	}

	uriSAN := &url.URL{
		Scheme: daemonv1.SPIFFEScheme,
		Host:   daemonv1.SPIFFEHost,
		Path:   "/sandbox/instance/" + sandboxID,
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		BasicConstraintsValid: true,
		IsCA:                  false,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:              []string{daemonv1.InstanceSNI(sandboxID)},
		URIs:                  []*url.URL{uriSAN},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, t.serverCA, key.Public(), t.serverKey)
	if err != nil {
		return nil, fmt.Errorf("sign sandbox instance leaf: %w", err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("encode sandbox instance key: %w", err)
	}

	certChain := append(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: t.serverCA.Raw})...,
	)
	return map[string][]byte{
		daemonv1.TLSCertFile:     certChain,
		daemonv1.TLSKeyFile:      pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}),
		daemonv1.TLSClientCAFile: bytes.Clone(t.clientCAPEM),
	}, nil
}
