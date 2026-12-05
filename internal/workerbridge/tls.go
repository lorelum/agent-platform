package workerbridge

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

const identityPrefix = "spiffe://agent-platform/worker-bridge/"

func roleCertificate(cert *x509.Certificate, identity string, usage x509.ExtKeyUsage) error {
	if len(cert.URIs) != 1 || cert.URIs[0].String() != identity || !slices.Contains(cert.ExtKeyUsage, usage) || cert.IsCA {
		return fmt.Errorf("certificate lacks required worker bridge identity or explicit TLS usage")
	}
	return nil
}

func workerTLS(podUID, certPath, keyPath, caPath string) (*tls.Config, error) {
	if podUID == "" || strings.IndexFunc(podUID, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-')
	}) >= 0 {
		return nil, fmt.Errorf("WORKER_BRIDGE_POD_UID must be a nonempty lowercase Pod UID")
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("load Worker TLS key pair: %w", err)
	}
	if err := roleCertificate(cert.Leaf, identityPrefix+"worker/"+podUID, x509.ExtKeyUsageServerAuth); err != nil {
		return nil, fmt.Errorf("Worker TLS certificate: %w", err)
	}
	if now := time.Now(); now.Before(cert.Leaf.NotBefore) || now.After(cert.Leaf.NotAfter) {
		return nil, fmt.Errorf("Worker TLS certificate outside validity period")
	}
	ca, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("load central client CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("central client CA file contains no certificate")
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		NextProtos:   []string{"http/1.1"},
		VerifyConnection: func(cs tls.ConnectionState) error {
			return roleCertificate(cs.PeerCertificates[0], identityPrefix+"central", x509.ExtKeyUsageClientAuth)
		},
	}, nil
}
