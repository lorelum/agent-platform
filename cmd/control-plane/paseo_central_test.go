package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type testCertBundle struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM []byte
	keyPEM  []byte
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock(t time.Time) *testClock { return &testClock{now: t} }

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func makeTestCA(t *testing.T, cn string, notBefore, notAfter time.Time, parent *testCertBundle) testCertBundle {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		t.Fatal(err)
	}
	ski := make([]byte, 16)
	if _, err := rand.Read(ski); err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		SubjectKeyId:          ski,
	}
	issuer, signer := tmpl, key
	if parent != nil {
		issuer, signer = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, issuer, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return testCertBundle{
		cert:    cert,
		key:     key,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
	}
}

func makeTestLeaf(t *testing.T, cn string, issuer *testCertBundle, notBefore, notAfter time.Time, dns []string, uris []string, ekus []x509.ExtKeyUsage) testCertBundle {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		t.Fatal(err)
	}
	var parsedURIs []*url.URL
	for _, raw := range uris {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		parsedURIs = append(parsedURIs, u)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           ekus,
		DNSNames:              dns,
		URIs:                  parsedURIs,
		BasicConstraintsValid: true,
	}
	parentCert, parentKey := tmpl, key
	if issuer != nil {
		parentCert, parentKey = issuer.cert, issuer.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parentCert, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return testCertBundle{
		cert:    cert,
		key:     key,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
	}
}

func writeAdmissionFiles(t *testing.T, dir string, caPEM, certPEM, keyPEM []byte) {
	t.Helper()
	if caPEM != nil {
		if err := os.WriteFile(filepath.Join(dir, "ca.crt"), caPEM, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.crt"), certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.key"), keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPaseoAdmissionTLSStartupValidation(t *testing.T) {
	baseNow := time.Now().UTC().Truncate(time.Second)
	ca := makeTestCA(t, "admission-ca", baseNow.Add(-time.Hour), baseNow.Add(365*24*time.Hour), nil)
	otherCA := makeTestCA(t, "other-ca", baseNow.Add(-time.Hour), baseNow.Add(365*24*time.Hour), nil)
	validDNS := []string{"control-plane", "control-plane.agents.svc"}

	expired := makeTestLeaf(t, "expired", &ca, baseNow.Add(-2*time.Hour), baseNow.Add(-time.Minute), validDNS, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	clientOnly := makeTestLeaf(t, "client-only", &ca, baseNow.Add(-time.Hour), baseNow.Add(time.Hour), validDNS, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})
	missingRequiredDNS := makeTestLeaf(t, "missing-control-plane-dns", &ca, baseNow.Add(-time.Hour), baseNow.Add(time.Hour), []string{"control-plane.agents.svc"}, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	selfSigned := makeTestLeaf(t, "self-signed", nil, baseNow.Add(-time.Hour), baseNow.Add(time.Hour), validDNS, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	separateCALeaf := makeTestLeaf(t, "separate-ca", &otherCA, baseNow.Add(-time.Hour), baseNow.Add(time.Hour), validDNS, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	spoofedIssuerCA := testCertBundle{
		cert: &x509.Certificate{
			Subject:               ca.cert.Subject,
			RawSubject:            ca.cert.RawSubject,
			SubjectKeyId:          ca.cert.SubjectKeyId,
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign,
		},
		key: otherCA.key,
	}
	spoofedClaimLeaf := makeTestLeaf(t, "spoofed-claim", &spoofedIssuerCA, baseNow.Add(-time.Hour), baseNow.Add(time.Hour), validDNS, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	leafA := makeTestLeaf(t, "leaf-a", &ca, baseNow.Add(-time.Hour), baseNow.Add(time.Hour), validDNS, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	leafB := makeTestLeaf(t, "leaf-b", &ca, baseNow.Add(-time.Hour), baseNow.Add(time.Hour), validDNS, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})

	cases := []struct {
		name    string
		caPEM   []byte
		certPEM []byte
		keyPEM  []byte
	}{
		{name: "expired server leaf", caPEM: ca.certPEM, certPEM: expired.certPEM, keyPEM: expired.keyPEM},
		{name: "clientAuth only leaf", caPEM: ca.certPEM, certPEM: clientOnly.certPEM, keyPEM: clientOnly.keyPEM},
		{name: "missing required control-plane DNS", caPEM: ca.certPEM, certPEM: missingRequiredDNS.certPEM, keyPEM: missingRequiredDNS.keyPEM},
		{name: "CA certificate used as server leaf", caPEM: ca.certPEM, certPEM: ca.certPEM, keyPEM: ca.keyPEM},
		{name: "self-signed non-CA leaf", caPEM: ca.certPEM, certPEM: selfSigned.certPEM, keyPEM: selfSigned.keyPEM},
		{name: "separate untrusted CA leaf", caPEM: ca.certPEM, certPEM: separateCALeaf.certPEM, keyPEM: separateCALeaf.keyPEM},
		{name: "bundled untrusted root in tls.crt", caPEM: ca.certPEM, certPEM: append(bytes.Clone(separateCALeaf.certPEM), otherCA.certPEM...), keyPEM: separateCALeaf.keyPEM},
		{name: "claims admission CA issuer with invalid signature", caPEM: ca.certPEM, certPEM: spoofedClaimLeaf.certPEM, keyPEM: spoofedClaimLeaf.keyPEM},
		{name: "key pair mismatch", caPEM: ca.certPEM, certPEM: leafA.certPEM, keyPEM: leafB.keyPEM},
		{name: "non-CA certificate in ca.crt", caPEM: leafA.certPEM, certPEM: leafA.certPEM, keyPEM: leafA.keyPEM},
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeAdmissionFiles(t, dir, tc.caPEM, tc.certPEM, tc.keyPEM)
			_, err := paseoAdmissionTLSWithClock(dir, "agents", logger, func() time.Time { return baseNow })
			if err == nil {
				t.Fatalf("expected startup failure for %s", tc.name)
			}
		})
	}
}

func TestPaseoAdmissionTLSHotReloadRecoveryAndNoSNI(t *testing.T) {
	t.Run("self-hosted", func(t *testing.T) {
		testAdmissionRotation(t, "control-plane", "control-plane.example.svc.cluster.local")
	})
	t.Run("namespace FQDN only", func(t *testing.T) {
		testAdmissionRotation(t, "control-plane.example.svc.cluster.local", "control-plane")
	})
}

func testAdmissionRotation(t *testing.T, serviceDNS, otherDNS string) {
	baseNow := time.Now().UTC().Truncate(time.Second)
	clock := newTestClock(baseNow)
	dir := t.TempDir()

	ca := makeTestCA(t, "admission-ca", baseNow.Add(-time.Hour), baseNow.Add(365*24*time.Hour), nil)
	intermediateCA := makeTestCA(t, "admission-intermediate", baseNow.Add(-time.Hour), baseNow.Add(180*24*time.Hour), &ca)
	rogueCA := makeTestCA(t, "rogue-ca", baseNow.Add(-time.Hour), baseNow.Add(365*24*time.Hour), nil)
	spoofedCA := testCertBundle{
		cert: &x509.Certificate{
			Subject:               ca.cert.Subject,
			RawSubject:            ca.cert.RawSubject,
			SubjectKeyId:          ca.cert.SubjectKeyId,
			IsCA:                  true,
			BasicConstraintsValid: true,
			KeyUsage:              x509.KeyUsageCertSign,
		},
		key: rogueCA.key,
	}

	fullBootstrapDNS := []string{serviceDNS}
	if serviceDNS == "control-plane" {
		fullBootstrapDNS = append(fullBootstrapDNS, "control-plane.example", "control-plane.example.svc", otherDNS)
	}
	cert1 := makeTestLeaf(t, "cp-v1", &ca, baseNow.Add(-time.Hour), baseNow.Add(2*time.Hour), fullBootstrapDNS, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	cert2 := makeTestLeaf(t, "cp-v2", &ca, baseNow.Add(-time.Hour), baseNow.Add(3*time.Hour), []string{serviceDNS}, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	certViaIntermediate := makeTestLeaf(t, "cp-intermediate", &intermediateCA, baseNow.Add(-time.Hour), baseNow.Add(4*time.Hour), []string{serviceDNS}, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	changedName := makeTestLeaf(t, "cp-other-name", &ca, baseNow.Add(-time.Hour), baseNow.Add(4*time.Hour), []string{otherDNS}, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	cert3 := makeTestLeaf(t, "cp-v3", &ca, baseNow.Add(-time.Hour), baseNow.Add(24*time.Hour), fullBootstrapDNS, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	rogueCert := makeTestLeaf(t, "cp-rogue", &rogueCA, baseNow.Add(-time.Hour), baseNow.Add(24*time.Hour), fullBootstrapDNS, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	spoofedCert := makeTestLeaf(t, "cp-spoofed", &spoofedCA, baseNow.Add(-time.Hour), baseNow.Add(24*time.Hour), fullBootstrapDNS, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	wrongDNSCert := makeTestLeaf(t, "cp-wrong-dns", &ca, baseNow.Add(-time.Hour), baseNow.Add(24*time.Hour), []string{"other-service.agents.svc"}, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	wrongEKUCert := makeTestLeaf(t, "cp-wrong-eku", &ca, baseNow.Add(-time.Hour), baseNow.Add(24*time.Hour), fullBootstrapDNS, nil, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})

	centralClient := makeTestLeaf(t, "central", &ca, baseNow.Add(-time.Hour), baseNow.Add(30*24*time.Hour), nil, []string{"spiffe://agent-platform/paseo-admission/central"}, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})
	wrongClient := makeTestLeaf(t, "wrong-client", &ca, baseNow.Add(-time.Hour), baseNow.Add(30*24*time.Hour), nil, []string{"spiffe://agent-platform/paseo-admission/other"}, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})

	writeAdmissionFiles(t, dir, ca.certPEM, cert1.certPEM, cert1.keyPEM)

	var logs syncLogBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if serviceDNS != "control-plane" {
		if _, err := paseoAdmissionTLSWithClock(dir, "other", logger, clock.Now); err == nil {
			t.Fatal("accepted the Service FQDN of another namespace")
		}
	}
	tlsCfg, err := paseoAdmissionTLSWithClock(dir, "example", logger, clock.Now)
	if err != nil {
		t.Fatalf("paseoAdmissionTLSWithClock: %v", err)
	}
	if len(tlsCfg.Certificates) != 0 || tlsCfg.GetCertificate == nil {
		t.Fatal("admission tls.Config must use GetCertificate without static Certificates")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		TLSConfig: tlsCfg,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}),
	}
	go func() {
		_ = srv.ServeTLS(ln, "", "")
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})

	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	clientPair, err := tls.X509KeyPair(centralClient.certPEM, centralClient.keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	wrongPair, err := tls.X509KeyPair(wrongClient.certPEM, wrongClient.keyPEM)
	if err != nil {
		t.Fatal(err)
	}

	sessionCache := tls.NewLRUClientSessionCache(0)
	dialServer := func(serverName string, clientCert tls.Certificate, noSNI bool) (*x509.Certificate, error) {
		cfg := &tls.Config{
			MinVersion:         tls.VersionTLS13,
			RootCAs:            roots,
			ServerName:         serverName,
			Certificates:       []tls.Certificate{clientCert},
			ClientSessionCache: sessionCache,
			Time:               clock.Now,
			InsecureSkipVerify: noSNI,
		}
		if noSNI {
			cfg.VerifyPeerCertificate = func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
				peer, err := x509.ParseCertificate(rawCerts[0])
				if err != nil {
					return err
				}
				intermediates := x509.NewCertPool()
				for _, raw := range rawCerts[1:] {
					c, err := x509.ParseCertificate(raw)
					if err != nil {
						return err
					}
					intermediates.AddCert(c)
				}
				_, err = peer.Verify(x509.VerifyOptions{
					Roots:         roots,
					Intermediates: intermediates,
					CurrentTime:   clock.Now(),
					KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
				})
				return err
			}
		}
		conn, err := tls.Dial("tcp", ln.Addr().String(), cfg)
		if err != nil {
			return nil, err
		}
		defer conn.Close()
		if _, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: control-plane\r\nConnection: close\r\n\r\n")); err != nil {
			return nil, err
		}
		buf := make([]byte, 64)
		if _, err := conn.Read(buf); err != nil {
			return nil, err
		}
		state := conn.ConnectionState()
		if state.DidResume {
			return nil, errors.New("admission TLS handshake unexpectedly resumed a cached session")
		}
		return state.PeerCertificates[0], nil
	}

	// 1. Initial handshake serves cert1 and enforces VerifyPaseoCentral.
	peer, err := dialServer(serviceDNS, clientPair, false)
	if err != nil {
		t.Fatalf("initial handshake: %v", err)
	}
	if !bytes.Equal(peer.Raw, cert1.cert.Raw) {
		t.Fatalf("initial peer serial = %v, want cert1 %v", peer.SerialNumber, cert1.cert.SerialNumber)
	}
	if _, err := dialServer(serviceDNS, wrongPair, false); err == nil {
		t.Fatal("expected VerifyPaseoCentral to reject wrong client URI")
	}

	// 2. Intermediate-chained rotation signed by fixed Admission CA succeeds without restarting.
	writeAdmissionFiles(t, dir, nil, append(bytes.Clone(certViaIntermediate.certPEM), intermediateCA.certPEM...), certViaIntermediate.keyPEM)
	peer, err = dialServer(serviceDNS, clientPair, false)
	if err != nil {
		t.Fatalf("intermediate-chained reload handshake: %v", err)
	}
	if !bytes.Equal(peer.Raw, certViaIntermediate.cert.Raw) {
		t.Fatalf("intermediate peer serial = %v, want %v", peer.SerialNumber, certViaIntermediate.cert.SerialNumber)
	}

	// 3. Rotation retaining only the required service name works with and without SNI.
	writeAdmissionFiles(t, dir, nil, cert2.certPEM, cert2.keyPEM)
	peer, err = dialServer(serviceDNS, clientPair, false)
	if err != nil {
		t.Fatalf("reloaded handshake with SNI: %v", err)
	}
	if !bytes.Equal(peer.Raw, cert2.cert.Raw) {
		t.Fatalf("reloaded peer serial = %v, want cert2 %v", peer.SerialNumber, cert2.cert.SerialNumber)
	}
	peerNoSNI, err := dialServer("", clientPair, true)
	if err != nil {
		t.Fatalf("reloaded handshake without SNI: %v", err)
	}
	if !bytes.Equal(peerNoSNI.Raw, cert2.cert.Raw) {
		t.Fatalf("no-SNI peer serial = %v, want cert2 %v", peerNoSNI.SerialNumber, cert2.cert.SerialNumber)
	}

	t.Run("nil logger keeps valid certificate during key rotation", func(t *testing.T) {
		root := t.TempDir()
		writeAdmissionFiles(t, root, ca.certPEM, cert2.certPEM, cert2.keyPEM)
		cfg, err := paseoAdmissionTLSWithClock(root, "example", nil, clock.Now)
		if err != nil {
			t.Fatal(err)
		}
		writeAdmissionFiles(t, root, nil, cert3.certPEM, cert2.keyPEM)
		got, err := cfg.GetCertificate(&tls.ClientHelloInfo{})
		if err != nil || !bytes.Equal(got.Certificate[0], cert2.cert.Raw) {
			t.Fatalf("expected previous valid leaf on key mismatch: %v", err)
		}
	})

	// 4. Old valid + bad replacements must keep cert2 and warn (no credential leak).
	for _, bad := range []struct {
		name    string
		certPEM []byte
		keyPEM  []byte
	}{
		{"mid-rotation key mismatch", cert3.certPEM, cert2.keyPEM},
		{"corrupt PEM", []byte("not-a-cert"), cert2.keyPEM},
		{"wrong CA", rogueCert.certPEM, rogueCert.keyPEM},
		{"wrong CA with bundled root", append(bytes.Clone(rogueCert.certPEM), rogueCA.certPEM...), rogueCert.keyPEM},
		{"spoofed issuer DN and AKI", spoofedCert.certPEM, spoofedCert.keyPEM},
		{"wrong DNS", wrongDNSCert.certPEM, wrongDNSCert.keyPEM},
		{"lost startup service name", changedName.certPEM, changedName.keyPEM},
		{"wrong EKU", wrongEKUCert.certPEM, wrongEKUCert.keyPEM},
	} {
		writeAdmissionFiles(t, dir, nil, bad.certPEM, bad.keyPEM)
		got, err := dialServer(serviceDNS, clientPair, false)
		if err != nil {
			t.Fatalf("%s: expected fallback to valid cert2, got err: %v", bad.name, err)
		}
		if !bytes.Equal(got.Raw, cert2.cert.Raw) {
			t.Fatalf("%s: peer serial = %v, want valid cert2 %v", bad.name, got.SerialNumber, cert2.cert.SerialNumber)
		}
	}
	logOutput := logs.String()
	if !strings.Contains(logOutput, "keeping current valid certificate") {
		t.Fatalf("expected warning log when keeping valid certificate, got: %s", logOutput)
	}
	if strings.Contains(logOutput, "BEGIN PRIVATE KEY") || strings.Contains(logOutput, "BEGIN CERTIFICATE") {
		t.Fatalf("credential material leaked into admission logs: %s", logOutput)
	}

	// 5. Advance clock past cert2 expiration while files remain invalid -> GetCertificate returns error (never serves expired cert2).
	clock.Advance(4 * time.Hour)
	if _, err := tlsCfg.GetCertificate(&tls.ClientHelloInfo{ServerName: serviceDNS}); err == nil {
		t.Fatal("GetCertificate must return error when cached cert is expired and replacement is invalid")
	}
	if _, err := dialServer(serviceDNS, clientPair, false); err == nil {
		t.Fatal("handshake must fail when cached cert is expired and replacement is invalid")
	}

	// 6. Restore valid files (cert3) -> automatic recovery without restarting server, including concurrent handshakes.
	writeAdmissionFiles(t, dir, nil, cert3.certPEM, cert3.keyPEM)
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			got, err := dialServer(serviceDNS, clientPair, false)
			if err != nil {
				errCh <- err
				return
			}
			if !bytes.Equal(got.Raw, cert3.cert.Raw) {
				errCh <- os.ErrInvalid
			}
		})
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent recovery handshake failed: %v", err)
	}
}
