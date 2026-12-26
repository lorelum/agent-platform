package sandboxpki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net/url"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TrustSecrets(t *testing.T, cpNamespace string, sharedCA bool, serverCATTL, clientCATTL, cpLeafTTL time.Duration) (*corev1.Secret, *corev1.Secret) {
	t.Helper()
	now := time.Now().UTC()
	genCA := func(serial int64, ttl time.Duration) (*x509.Certificate, *ecdsa.PrivateKey, []byte, []byte) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(serial),
			NotBefore:             now.Add(-time.Hour),
			NotAfter:              now.Add(ttl),
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		privDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER})
	}

	sCA, sKey, sCertPEM, sKeyPEM := genCA(1, serverCATTL)
	cCA, cKey, cCertPEM := sCA, sKey, sCertPEM
	if !sharedCA {
		cCA, cKey, cCertPEM, _ = genCA(2, clientCATTL)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(daemonv1.CPClientSPIFFE)
	leafTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(3),
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(cpLeafTTL),
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		URIs:                  []*url.URL{u},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, cCA, leafKey.Public(), cKey)
	if err != nil {
		t.Fatal(err)
	}
	leafPrivDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}

	caSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "sandbox-server-ca", Namespace: cpNamespace},
		Data:       map[string][]byte{corev1.TLSCertKey: sCertPEM, corev1.TLSPrivateKeyKey: sKeyPEM},
	}
	clientSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "sandbox-cp-client", Namespace: cpNamespace},
		Data: map[string][]byte{
			"ca.crt":                cCertPEM,
			corev1.TLSCertKey:       pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
			corev1.TLSPrivateKeyKey: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: leafPrivDER}),
		},
	}
	return caSec, clientSec
}
