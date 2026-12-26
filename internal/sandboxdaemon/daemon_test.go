package sandboxdaemon

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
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

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

type testPKI struct {
	serverCA     *x509.Certificate
	serverCAKey  *ecdsa.PrivateKey
	clientCA     *x509.Certificate
	clientCAKey  *ecdsa.PrivateKey
	serverCAPEM  []byte
	clientCAPEM  []byte
	cpClientCert tls.Certificate
}

func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	now := time.Now().UTC()
	genCA := func() (*x509.Certificate, *ecdsa.PrivateKey, []byte) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			NotBefore:             now.Add(-time.Hour),
			NotAfter:              now.Add(48 * time.Hour),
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
		return cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	sCA, sKey, sPEM := genCA()
	cCA, cKey, cPEM := genCA()
	cpCert := issueTestLeaf(t, cCA, cKey, daemonv1.CPClientSPIFFE, nil, x509.ExtKeyUsageClientAuth, now)
	return &testPKI{
		serverCA:     sCA,
		serverCAKey:  sKey,
		clientCA:     cCA,
		clientCAKey:  cKey,
		serverCAPEM:  sPEM,
		clientCAPEM:  cPEM,
		cpClientCert: cpCert,
	}
}

func issueTestLeaf(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, spiffeURI string, dnsNames []string, eku x509.ExtKeyUsage, now time.Time) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var uris []*url.URL
	if spiffeURI != "" {
		u, err := url.Parse(spiffeURI)
		if err != nil {
			t.Fatal(err)
		}
		uris = []*url.URL{u}
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(2 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{eku},
		DNSNames:     dnsNames,
		URIs:         uris,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, key.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return pair
}

func writeInstanceTLS(t *testing.T, pki *testPKI, sandboxID string) string {
	t.Helper()
	dir := t.TempDir()
	now := time.Now().UTC()
	pair := issueTestLeaf(t, pki.serverCA, pki.serverCAKey, daemonv1.InstanceSPIFFE(sandboxID), []string{daemonv1.InstanceSNI(sandboxID)}, x509.ExtKeyUsageServerAuth, now)
	certChain := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]}), pki.serverCAPEM...)
	keyDER, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(filepath.Join(dir, daemonv1.TLSCertFile), certChain, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, daemonv1.TLSKeyFile), keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, daemonv1.TLSClientCAFile), pki.clientCAPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func newTestClient(t *testing.T, pki *testPKI, sandboxID string, clientCert tls.Certificate) *http.Client {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(pki.serverCA)
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
			TLSClientConfig: &tls.Config{
				MinVersion:   tls.VersionTLS13,
				ServerName:   daemonv1.InstanceSNI(sandboxID),
				RootCAs:      roots,
				Certificates: []tls.Certificate{clientCert},
			},
		},
	}
}

func startTestServer(t *testing.T, pki *testPKI, sandboxID, podUID string, clock func() time.Time) (*Server, *StateMachine, Layout, string) {
	t.Helper()
	workRoot := filepath.Join(t.TempDir(), "work")
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(workRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		t.Fatal(err)
	}
	layout := NewLayout(workRoot, stateDir)
	if err := layout.CheckStartup(); err != nil {
		t.Fatalf("CheckStartup: %v", err)
	}
	now := clock()
	sm, err := NewStateMachine(StateConfig{
		SandboxID:   sandboxID,
		PodUID:      podUID,
		WorkRoot:    workRoot,
		DeadlineAt:  now.Add(30 * time.Minute),
		IdleTimeout: 5 * time.Minute,
		Now:         clock,
	})
	if err != nil {
		t.Fatalf("NewStateMachine: %v", err)
	}
	tlsDir := writeInstanceTLS(t, pki, sandboxID)
	srv, err := NewServer(ServerConfig{
		ListenAddr: "127.0.0.1:0",
		TLSDir:     tlsDir,
		State:      sm,
		Layout:     layout,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsLn := tls.NewListener(rawLn, srv.HTTPServer().TLSConfig)
	go func() { _ = srv.HTTPServer().Serve(tlsLn) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.HTTPServer().Shutdown(ctx)
	})
	return srv, sm, layout, rawLn.Addr().String()
}

func doReq(t *testing.T, client *http.Client, method, addr, path string, headers map[string]string, body string) (*http.Response, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, "https://"+addr+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request %s %s failed: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, data
}

func TestLayoutStartupAndRepeatReady(t *testing.T) {
	workRoot := filepath.Join(t.TempDir(), "work")
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(filepath.Join(workRoot, "workspace"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := NewLayout(workRoot, stateDir).CheckStartup(); err == nil {
		t.Fatal("expected CheckStartup to fail when /work/workspace is pre-created")
	}

	// Clean startup succeeds, and subsequent /work/workspace creation does NOT break repeat /v1/ready checks.
	if err := os.Remove(filepath.Join(workRoot, "workspace")); err != nil {
		t.Fatal(err)
	}
	l := NewLayout(workRoot, stateDir)
	if err := l.CheckStartup(); err != nil {
		t.Fatalf("expected clean CheckStartup: %v", err)
	}
	if err := os.Mkdir(l.Workspace, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := l.CheckRuntimeWritable(); err != nil {
		t.Fatalf("repeat runtime check should succeed after workspace created: %v", err)
	}
}

func TestServerMTLSIdentityAndProtocolValidation(t *testing.T) {
	const (
		sandboxID = "11111111-1111-4111-8111-111111111111"
		podUID    = "22222222-2222-4222-8222-222222222222"
	)
	pki := newTestPKI(t)
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	_, _, layout, addr := startTestServer(t, pki, sandboxID, podUID, func() time.Time { return now })

	goodClient := newTestClient(t, pki, sandboxID, pki.cpClientCert)
	goodHeaders := map[string]string{
		daemonv1.HeaderProtocol:  daemonv1.ProtocolVersion,
		daemonv1.HeaderSandboxID: sandboxID,
		daemonv1.HeaderPodUID:    podUID,
	}

	// 1. Valid /v1/ready succeeds and echoes all 3 headers.
	resp, data := doReq(t, goodClient, http.MethodGet, addr, daemonv1.PathReady, goodHeaders, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ready status=%d body=%s", resp.StatusCode, data)
	}
	if resp.Header.Get(daemonv1.HeaderProtocol) != "v1" || resp.Header.Get(daemonv1.HeaderSandboxID) != sandboxID || resp.Header.Get(daemonv1.HeaderPodUID) != podUID {
		t.Fatalf("missing echoed identity headers: %+v", resp.Header)
	}
	var ready daemonv1.ReadyResponse
	if err := json.Unmarshal(data, &ready); err != nil {
		t.Fatal(err)
	}
	if ready.WorkspacePreexisting || ready.Lifecycle != daemonv1.LifecycleRunning || ready.ExecMaxTimeoutSeconds != 25200 {
		t.Fatalf("unexpected ready payload: %+v", ready)
	}

	// Subsequent /work/workspace creation must NOT break repeated /v1/ready.
	if err := os.Mkdir(layout.Workspace, 0o750); err != nil {
		t.Fatal(err)
	}
	resp, data = doReq(t, goodClient, http.MethodGet, addr, daemonv1.PathReady, goodHeaders, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("repeat ready after workspace creation failed: status=%d body=%s", resp.StatusCode, data)
	}

	// 2. Wrong protocol -> 426; wrong sandbox ID -> 409; wrong Pod UID -> 409.
	badProto := map[string]string{daemonv1.HeaderProtocol: "v2", daemonv1.HeaderSandboxID: sandboxID, daemonv1.HeaderPodUID: podUID}
	resp, data = doReq(t, goodClient, http.MethodGet, addr, daemonv1.PathReady, badProto, "")
	if resp.StatusCode != http.StatusUpgradeRequired || !bytes.Contains(data, []byte(daemonv1.ErrCodeProtocolVersionUnsupported)) {
		t.Fatalf("expected 426 PROTOCOL_VERSION_UNSUPPORTED, got %d %s", resp.StatusCode, data)
	}

	badID := map[string]string{daemonv1.HeaderProtocol: "v1", daemonv1.HeaderSandboxID: "99999999-9999-4999-8999-999999999999", daemonv1.HeaderPodUID: podUID}
	resp, data = doReq(t, goodClient, http.MethodGet, addr, daemonv1.PathReady, badID, "")
	if resp.StatusCode != http.StatusConflict || !bytes.Contains(data, []byte(daemonv1.ErrCodeInstanceMismatch)) {
		t.Fatalf("expected 409 INSTANCE_MISMATCH, got %d %s", resp.StatusCode, data)
	}

	badUID := map[string]string{daemonv1.HeaderProtocol: "v1", daemonv1.HeaderSandboxID: sandboxID, daemonv1.HeaderPodUID: "other-uid"}
	resp, data = doReq(t, goodClient, http.MethodGet, addr, daemonv1.PathReady, badUID, "")
	if resp.StatusCode != http.StatusConflict || !bytes.Contains(data, []byte(daemonv1.ErrCodePodUIDMismatch)) {
		t.Fatalf("expected 409 POD_UID_MISMATCH, got %d %s", resp.StatusCode, data)
	}

	// Duplicate identity header must be rejected.
	dupReq, _ := http.NewRequest(http.MethodGet, "https://"+addr+daemonv1.PathReady, nil)
	dupReq.Header.Add(daemonv1.HeaderProtocol, "v1")
	dupReq.Header.Add(daemonv1.HeaderSandboxID, sandboxID)
	dupReq.Header.Add(daemonv1.HeaderPodUID, podUID)
	dupReq.Header.Add(daemonv1.HeaderPodUID, "spoofed-uid")
	dupResp, err := goodClient.Do(dupReq)
	if err != nil {
		t.Fatal(err)
	}
	dupResp.Body.Close()
	if dupResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for duplicate Pod UID header, got %d", dupResp.StatusCode)
	}

	// 3. Unknown route -> 404; wrong method -> 405; unknown JSON field -> 400.
	resp, _ = doReq(t, goodClient, http.MethodPost, addr, "/v1/unknown-route", goodHeaders, "{}")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown route, got %d", resp.StatusCode)
	}
	resp, _ = doReq(t, goodClient, http.MethodPost, addr, daemonv1.PathStatus, goodHeaders, "")
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for POST /v1/status, got %d", resp.StatusCode)
	}
	resp, _ = doReq(t, goodClient, http.MethodPost, addr, daemonv1.PathStop, goodHeaders, `{"reason":"deleted_by_caller","extra":1}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown field, got %d", resp.StatusCode)
	}

	// 4. Wrong client SPIFFE URI and wrong CA are rejected at TLS handshake.
	wrongURICert := issueTestLeaf(t, pki.clientCA, pki.clientCAKey, "spiffe://agent-platform/worker-bridge/central", nil, x509.ExtKeyUsageClientAuth, time.Now().UTC())
	wrongURIClient := newTestClient(t, pki, sandboxID, wrongURICert)
	req, _ := http.NewRequest(http.MethodGet, "https://"+addr+daemonv1.PathReady, nil)
	if _, err := wrongURIClient.Do(req); err == nil {
		t.Fatal("expected TLS handshake failure for wrong client SPIFFE URI")
	}

	wrongEKUCert := issueTestLeaf(t, pki.clientCA, pki.clientCAKey, daemonv1.CPClientSPIFFE, nil, x509.ExtKeyUsageServerAuth, time.Now().UTC())
	wrongEKUClient := newTestClient(t, pki, sandboxID, wrongEKUCert)
	if _, err := wrongEKUClient.Do(req); err == nil {
		t.Fatal("expected TLS handshake failure for missing ClientAuth EKU")
	}
}

func TestServerRejectsClientCASignedLeafAndCorruptChain(t *testing.T) {
	const (
		sandboxID = "11111111-1111-4111-8111-111111111111"
		podUID    = "22222222-2222-4222-8222-222222222222"
	)
	pki := newTestPKI(t)
	now := time.Now().UTC()
	makeState := func() *StateMachine {
		sm, err := NewStateMachine(StateConfig{
			SandboxID:   sandboxID,
			PodUID:      podUID,
			DeadlineAt:  now.Add(30 * time.Minute),
			IdleTimeout: 5 * time.Minute,
			Now:         func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		return sm
	}
	writeDir := func(certPEM, keyPEM, clientCAPEM []byte) string {
		dir := t.TempDir()
		for name, b := range map[string][]byte{
			daemonv1.TLSCertFile:     certPEM,
			daemonv1.TLSKeyFile:      keyPEM,
			daemonv1.TLSClientCAFile: clientCAPEM,
		} {
			if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	encodePair := func(pair tls.Certificate) ([]byte, []byte) {
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]})
		keyDER, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
		if err != nil {
			t.Fatal(err)
		}
		return certPEM, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	}

	newServerFor := func(certPEM, keyPEM, clientCAPEM []byte) error {
		_, err := NewServer(ServerConfig{
			ListenAddr: "127.0.0.1:0",
			TLSDir:     writeDir(certPEM, keyPEM, clientCAPEM),
			State:      makeState(),
			Now:        func() time.Time { return now },
		})
		return err
	}

	// 1. Valid independent single leaf (no bundled CA) MUST succeed.
	goodLeaf := issueTestLeaf(t, pki.serverCA, pki.serverCAKey, daemonv1.InstanceSPIFFE(sandboxID), []string{daemonv1.InstanceSNI(sandboxID)}, x509.ExtKeyUsageServerAuth, now)
	goodCertPEM, goodKeyPEM := encodePair(goodLeaf)
	if err := newServerFor(goodCertPEM, goodKeyPEM, pki.clientCAPEM); err != nil {
		t.Fatalf("expected valid independent single leaf to succeed: %v", err)
	}

	// 2. Single leaf directly signed by clientCA (no bundled CA) MUST fail closed.
	sameRootLeaf := issueTestLeaf(t, pki.clientCA, pki.clientCAKey, daemonv1.InstanceSPIFFE(sandboxID), []string{daemonv1.InstanceSNI(sandboxID)}, x509.ExtKeyUsageServerAuth, now)
	sameCertPEM, sameKeyPEM := encodePair(sameRootLeaf)
	if err := newServerFor(sameCertPEM, sameKeyPEM, pki.clientCAPEM); err == nil {
		t.Fatal("expected single leaf signed by clientCA to be rejected")
	}

	// 3. Corrupted appended PEM blocks (invalid DER, invalid base64 sandwiched before a valid
	// server CA, and trailing non-PEM garbage) MUST all fail closed.
	corruptDERBlock := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not-a-valid-der-cert")})
	if err := newServerFor(append(append([]byte(nil), goodCertPEM...), corruptDERBlock...), goodKeyPEM, pki.clientCAPEM); err == nil {
		t.Fatal("expected corrupted appended CERTIFICATE block to be rejected")
	}
	invalidBase64Block := []byte("-----BEGIN CERTIFICATE-----\n!!!not-valid-base64!!!\n-----END CERTIFICATE-----\n")
	sandwichedChain := append(append(append([]byte(nil), goodCertPEM...), invalidBase64Block...), pki.serverCAPEM...)
	if err := newServerFor(sandwichedChain, goodKeyPEM, pki.clientCAPEM); err == nil {
		t.Fatal("expected leaf + invalid-base64 CERTIFICATE PEM + valid server CA to be rejected")
	}
	if err := newServerFor(append(append([]byte(nil), goodCertPEM...), []byte("trailing garbage\n")...), goodKeyPEM, pki.clientCAPEM); err == nil {
		t.Fatal("expected trailing non-PEM garbage in server cert to be rejected")
	}

	// 4. Leaf + intermediate CA signed by clientCA MUST fail closed.
	interKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	interTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(99),
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	interDER, err := x509.CreateCertificate(rand.Reader, interTmpl, pki.clientCA, interKey.Public(), pki.clientCAKey)
	if err != nil {
		t.Fatal(err)
	}
	interCert, err := x509.ParseCertificate(interDER)
	if err != nil {
		t.Fatal(err)
	}
	interLeaf := issueTestLeaf(t, interCert, interKey, daemonv1.InstanceSPIFFE(sandboxID), []string{daemonv1.InstanceSNI(sandboxID)}, x509.ExtKeyUsageServerAuth, now)
	interLeafPEM, interLeafKeyPEM := encodePair(interLeaf)
	interChain := append(interLeafPEM, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: interDER})...)
	if err := newServerFor(interChain, interLeafKeyPEM, pki.clientCAPEM); err == nil {
		t.Fatal("expected leaf with intermediate signed by clientCA to be rejected")
	}
}

func TestIdleFenceActivityArbitrationAndShutdown(t *testing.T) {
	const (
		sandboxID = "11111111-1111-4111-8111-111111111111"
		podUID    = "22222222-2222-4222-8222-222222222222"
	)
	var mu sync.Mutex
	cur := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	advance := func(d time.Duration) {
		mu.Lock()
		cur = cur.Add(d)
		mu.Unlock()
	}

	sm, err := NewStateMachine(StateConfig{
		SandboxID:   sandboxID,
		PodUID:      podUID,
		DeadlineAt:  cur.Add(30 * time.Minute),
		IdleTimeout: 5 * time.Minute,
		Now:         clock,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Read-only Status/Ready must NOT extend idleSince.
	advance(2 * time.Minute)
	st0 := sm.Status()
	if st0.IdleSince != "2026-12-24T12:00:00Z" {
		t.Fatalf("unexpected initial idleSince: %s", st0.IdleSince)
	}

	// Before idleTimeout -> 409 NOT_IDLE (uniform error envelope).
	_, errResp, code := sm.IdleFence()
	if code != http.StatusConflict || errResp == nil || errResp.Code != daemonv1.ErrCodeNotIdle {
		t.Fatalf("expected 409 NOT_IDLE, got %d %+v", code, errResp)
	}

	// reclaim_idle_fenced MUST fail while still running (cannot bypass idle-fence).
	_, errResp, code = sm.Stop(daemonv1.StopReasonReclaimIdleFenced, 2*time.Second)
	if code != http.StatusConflict || errResp == nil || errResp.Code != daemonv1.ErrCodeNotIdleFenced {
		t.Fatalf("expected 409 NOT_IDLE_FENCED, got %d %+v", code, errResp)
	}

	// Activity wins over idle-fence even after idleTimeout elapsed.
	advance(4 * time.Minute) // now = 12:06 (> 5m idle)
	opCtx, release, errResp, code := sm.TryAcquireActivity(context.Background(), "upload", "up-1")
	if code != http.StatusOK || errResp != nil {
		t.Fatalf("expected activity acquire, got %d %+v", code, errResp)
	}
	// Concurrent second activity -> 409 BUSY.
	_, _, busyErr, busyCode := sm.TryAcquireActivity(context.Background(), "exec", "ex-1")
	if busyCode != http.StatusConflict || busyErr == nil || busyErr.Code != daemonv1.ErrCodeBusy {
		t.Fatalf("expected 409 BUSY for second op, got %d %+v", busyCode, busyErr)
	}
	// IdleFence while active -> 409 BUSY with uniform details.activeOp.
	_, fenceErr, fenceCode := sm.IdleFence()
	if fenceCode != http.StatusConflict || fenceErr == nil || fenceErr.Code != daemonv1.ErrCodeBusy {
		t.Fatalf("expected 409 BUSY for idle-fence while active, got %d %+v", fenceCode, fenceErr)
	}

	// Release resets idleSince to 12:08.
	advance(2 * time.Minute) // now = 12:08
	release()
	if opCtx.Err() == nil {
		t.Fatal("expected released activity ctx to be cancelled")
	}
	if got := sm.Status().IdleSince; got != "2026-12-24T12:08:00Z" {
		t.Fatalf("expected idleSince reset to 12:08, got %s", got)
	}

	// Advance past idleTimeout -> local timer triggers idle_fenced WITHOUT shutting down.
	advance(5 * time.Minute) // now = 12:13
	sm.CheckLocalTimers()
	select {
	case ev := <-sm.ShutdownChan():
		t.Fatalf("idle_fenced must stay alive & queryable, got unexpected shutdown: %+v", ev)
	default:
	}
	st := sm.Status()
	if st.Lifecycle != daemonv1.LifecycleIdleFenced || st.FenceReason == nil || *st.FenceReason != daemonv1.FenceReasonIdleTimeout {
		t.Fatalf("expected idle_fenced status, got %+v", st)
	}
	// Idempotent IdleFence returns 200 fenced=true; new activity returns 409 IDLE_FENCED.
	fenceResp, fenceErr, fenceCode := sm.IdleFence()
	if fenceCode != http.StatusOK || fenceErr != nil || !fenceResp.Fenced || fenceResp.Reason != daemonv1.FenceReasonIdleTimeout {
		t.Fatalf("expected idempotent 200 fenced, got %d %+v %+v", fenceCode, fenceResp, fenceErr)
	}
	_, _, actErr, actCode := sm.TryAcquireActivity(context.Background(), "upload", "up-2")
	if actCode != http.StatusConflict || actErr == nil || actErr.Code != daemonv1.ErrCodeIdleFenced {
		t.Fatalf("expected 409 IDLE_FENCED after fence, got %d %+v", actCode, actErr)
	}

	// reclaim_idle_fenced now succeeds and emits graceful exit code 0.
	stopResp, stopErr, stopCode := sm.Stop(daemonv1.StopReasonReclaimIdleFenced, 2*time.Second)
	if stopCode != http.StatusOK || stopErr != nil || !stopResp.Accepted {
		t.Fatalf("expected 200 reclaim stop, got %d %+v %+v", stopCode, stopResp, stopErr)
	}
	ev := <-sm.ShutdownChan()
	if ev.ExitCode != daemonv1.ExitCodeGracefulStop {
		t.Fatalf("expected exit code 0, got %d", ev.ExitCode)
	}
}

func TestDeadlineCancelsActiveOpAndExits124(t *testing.T) {
	var mu sync.Mutex
	cur := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	sm, err := NewStateMachine(StateConfig{
		SandboxID:   "11111111-1111-4111-8111-111111111111",
		PodUID:      "22222222-2222-4222-8222-222222222222",
		DeadlineAt:  cur.Add(10 * time.Minute),
		IdleTimeout: 5 * time.Minute,
		Now:         clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	opCtx, release, errResp, code := sm.TryAcquireActivity(context.Background(), "upload", "up-long")
	if code != http.StatusOK || errResp != nil {
		t.Fatalf("acquire failed: %d %+v", code, errResp)
	}
	defer release()

	mu.Lock()
	cur = cur.Add(10 * time.Minute)
	mu.Unlock()
	sm.CheckLocalTimers()

	select {
	case <-opCtx.Done():
	default:
		t.Fatal("expected deadline to cancel active operation context immediately")
	}
	ev := <-sm.ShutdownChan()
	if ev.ExitCode != daemonv1.ExitCodeDeadlineExceeded {
		t.Fatalf("expected exit code 124 on deadline, got %d", ev.ExitCode)
	}
}

func TestConcurrentActivityVsIdleFenceMutualExclusion(t *testing.T) {
	for iter := 0; iter < 50; iter++ {
		start := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		now := start
		var mu sync.Mutex
		sm, err := NewStateMachine(StateConfig{
			SandboxID:   "11111111-1111-4111-8111-111111111111",
			PodUID:      "22222222-2222-4222-8222-222222222222",
			DeadlineAt:  start.Add(30 * time.Minute),
			IdleTimeout: 1 * time.Minute,
			Now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		now = start.Add(2 * time.Minute)
		mu.Unlock()

		gate := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		var actCode, fenceCode int
		var actErr, fenceErr *daemonv1.ErrorResponse
		var release func()

		go func() {
			defer wg.Done()
			<-gate
			_, release, actErr, actCode = sm.TryAcquireActivity(context.Background(), "upload", "up-race")
		}()
		go func() {
			defer wg.Done()
			<-gate
			_, fenceErr, fenceCode = sm.IdleFence()
		}()
		close(gate)
		wg.Wait()
		if release != nil {
			release()
		}

		// Exactly one of the two must win:
		actWon := actCode == http.StatusOK && fenceCode == http.StatusConflict && fenceErr != nil && fenceErr.Code == daemonv1.ErrCodeBusy
		fenceWon := fenceCode == http.StatusOK && actCode == http.StatusConflict && actErr != nil && actErr.Code == daemonv1.ErrCodeIdleFenced
		if actWon == fenceWon {
			t.Fatalf("iter %d: violated mutual exclusion: act=(%d,%+v) fence=(%d,%+v)", iter, actCode, actErr, fenceCode, fenceErr)
		}
	}
}

func TestShutdownTransitionIrreversibleAndInterleavings(t *testing.T) {
	newClockSM := func(t *testing.T, deadlineOffset, idleTimeout time.Duration) (*StateMachine, func(time.Duration)) {
		t.Helper()
		var mu sync.Mutex
		cur := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		sm, err := NewStateMachine(StateConfig{
			SandboxID:   "11111111-1111-4111-8111-111111111111",
			PodUID:      "22222222-2222-4222-8222-222222222222",
			DeadlineAt:  cur.Add(deadlineOffset),
			IdleTimeout: idleTimeout,
			Now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return cur
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return sm, func(d time.Duration) {
			mu.Lock()
			cur = cur.Add(d)
			mu.Unlock()
		}
	}

	// Case 1: Stop(deleted_by_caller) at 12:02, then deadline passes at 12:10 ->
	// CheckLocalTimers, Status, and re-entrant Stop must preserve initial stopping attribution and exit 0.
	t.Run("stop-before-deadline-preserves-initial-attribution", func(t *testing.T) {
		sm, advance := newClockSM(t, 10*time.Minute, 5*time.Minute)
		advance(2 * time.Minute) // 12:02
		resp1, errResp, code := sm.Stop(daemonv1.StopReasonDeletedByCaller, 2*time.Second)
		if code != http.StatusOK || errResp != nil || resp1.Lifecycle != daemonv1.LifecycleStopping || resp1.Reason != daemonv1.StopReasonDeletedByCaller || resp1.StoppedAt != "2026-12-24T12:02:00Z" {
			t.Fatalf("unexpected initial stop: code=%d resp=%+v err=%+v", code, resp1, errResp)
		}

		advance(9 * time.Minute) // 12:11 (past 12:10 deadline)
		sm.CheckLocalTimers()
		st := sm.Status()
		if st.Lifecycle != daemonv1.LifecycleStopping || st.FenceReason == nil || *st.FenceReason != daemonv1.FenceReasonExplicitStop || st.FencedAt == nil || *st.FencedAt != "2026-12-24T12:02:00Z" {
			t.Fatalf("deadline overwrote initial stop attribution: %+v", st)
		}
		resp2, errResp2, code2 := sm.Stop(daemonv1.StopReasonDeadlineExceeded, 2*time.Second)
		if code2 != http.StatusOK || errResp2 != nil || resp2.Lifecycle != daemonv1.LifecycleStopping || resp2.Reason != daemonv1.StopReasonDeletedByCaller || resp2.StoppedAt != "2026-12-24T12:02:00Z" {
			t.Fatalf("re-entrant stop did not preserve initial attribution: code=%d resp=%+v err=%+v", code2, resp2, errResp2)
		}
		ev := <-sm.ShutdownChan()
		if ev.ExitCode != daemonv1.ExitCodeGracefulStop || ev.Reason != daemonv1.StopReasonDeletedByCaller {
			t.Fatalf("unexpected shutdown event: %+v", ev)
		}
	})

	// Case 2: Deadline expires at 12:10, then Stop(deleted_by_caller) at 12:11 ->
	// must preserve deadline_expired, deadline_exceeded, 12:10 timestamp, and exit 124.
	t.Run("deadline-before-stop-preserves-deadline-attribution", func(t *testing.T) {
		sm, advance := newClockSM(t, 10*time.Minute, 5*time.Minute)
		advance(10 * time.Minute) // 12:10
		sm.CheckLocalTimers()

		advance(1 * time.Minute) // 12:11
		resp, errResp, code := sm.Stop(daemonv1.StopReasonDeletedByCaller, 2*time.Second)
		if code != http.StatusOK || errResp != nil || resp.Lifecycle != daemonv1.LifecycleDeadlineExpired || resp.Reason != daemonv1.StopReasonDeadlineExceeded || resp.StoppedAt != "2026-12-24T12:10:00Z" {
			t.Fatalf("stop overwrote deadline attribution: code=%d resp=%+v err=%+v", code, resp, errResp)
		}
		st := sm.Status()
		if st.Lifecycle != daemonv1.LifecycleDeadlineExpired || st.FenceReason == nil || *st.FenceReason != daemonv1.FenceReasonDeadlineExceeded || st.FencedAt == nil || *st.FencedAt != "2026-12-24T12:10:00Z" {
			t.Fatalf("status lost deadline attribution: %+v", st)
		}
		ev := <-sm.ShutdownChan()
		if ev.ExitCode != daemonv1.ExitCodeDeadlineExceeded || ev.Reason != daemonv1.StopReasonDeadlineExceeded {
			t.Fatalf("unexpected shutdown event: %+v", ev)
		}
	})

	// Case 3: idle_fenced (not yet shutdown) -> reaching deadlineAt MUST still transition to deadline_expired (exit 124).
	t.Run("idle-fenced-still-overridden-by-deadline", func(t *testing.T) {
		sm, advance := newClockSM(t, 10*time.Minute, 5*time.Minute)
		advance(5 * time.Minute) // 12:05
		sm.CheckLocalTimers()
		if st := sm.Status(); st.Lifecycle != daemonv1.LifecycleIdleFenced {
			t.Fatalf("expected idle_fenced, got %+v", st)
		}

		advance(5 * time.Minute) // 12:10 (deadline)
		sm.CheckLocalTimers()
		st := sm.Status()
		if st.Lifecycle != daemonv1.LifecycleDeadlineExpired || st.FenceReason == nil || *st.FenceReason != daemonv1.FenceReasonDeadlineExceeded || st.FencedAt == nil || *st.FencedAt != "2026-12-24T12:10:00Z" {
			t.Fatalf("deadline did not override idle_fenced: %+v", st)
		}
		if _, errResp, code := sm.Stop(daemonv1.StopReasonReclaimIdleFenced, 2*time.Second); code != http.StatusConflict || errResp == nil || errResp.Code != daemonv1.ErrCodeNotIdleFenced {
			t.Fatalf("expected 409 NOT_IDLE_FENCED after deadline, got %d %+v", code, errResp)
		}
		ev := <-sm.ShutdownChan()
		if ev.ExitCode != daemonv1.ExitCodeDeadlineExceeded {
			t.Fatalf("expected exit 124, got %+v", ev)
		}
	})

	// Case 4: idle_fenced (12:05) -> Stop(reclaim_idle_fenced) at 12:06 preserves original fencedAt (12:05)
	// while StoppedAt is the new timestamp (12:06), and re-entrant Stop is idempotent.
	t.Run("reclaim-idle-fenced-preserves-fencedAt-and-idempotent", func(t *testing.T) {
		sm, advance := newClockSM(t, 10*time.Minute, 5*time.Minute)
		advance(5 * time.Minute) // 12:05
		sm.CheckLocalTimers()

		advance(1 * time.Minute) // 12:06
		r1, e1, c1 := sm.Stop(daemonv1.StopReasonReclaimIdleFenced, 2*time.Second)
		if c1 != http.StatusOK || e1 != nil || r1.StoppedAt != "2026-12-24T12:06:00Z" {
			t.Fatalf("first reclaim stop failed: %d %+v %+v", c1, r1, e1)
		}
		st := sm.Status()
		if st.FencedAt == nil || *st.FencedAt != "2026-12-24T12:05:00Z" || st.FenceReason == nil || *st.FenceReason != daemonv1.FenceReasonIdleTimeout {
			t.Fatalf("expected original fencedAt 12:05 preserved after stop, got %+v", st)
		}
		advance(1 * time.Minute) // 12:07
		r2, e2, c2 := sm.Stop(daemonv1.StopReasonReclaimIdleFenced, 2*time.Second)
		if c2 != http.StatusOK || e2 != nil || r2.StoppedAt != "2026-12-24T12:06:00Z" || r2.Reason != daemonv1.StopReasonReclaimIdleFenced {
			t.Fatalf("re-entrant reclaim stop did not preserve initial state: %d %+v %+v", c2, r2, e2)
		}
		ev := <-sm.ShutdownChan()
		if ev.ExitCode != daemonv1.ExitCodeGracefulStop {
			t.Fatalf("expected exit 0, got %+v", ev)
		}
	})

	// Case 5: idle_fenced (12:05) -> normal explicit Stop(deleted_by_caller) at 12:06 also preserves
	// original fencedAt (12:05) while StoppedAt is 12:06.
	t.Run("idle-fenced-then-explicit-stop-preserves-fencedAt", func(t *testing.T) {
		sm, advance := newClockSM(t, 10*time.Minute, 5*time.Minute)
		advance(5 * time.Minute) // 12:05
		sm.CheckLocalTimers()

		advance(1 * time.Minute) // 12:06
		resp, errResp, code := sm.Stop(daemonv1.StopReasonDeletedByCaller, 2*time.Second)
		if code != http.StatusOK || errResp != nil || resp.StoppedAt != "2026-12-24T12:06:00Z" || resp.Reason != daemonv1.StopReasonDeletedByCaller {
			t.Fatalf("explicit stop after idle_fenced failed: %d %+v %+v", code, resp, errResp)
		}
		st := sm.Status()
		if st.Lifecycle != daemonv1.LifecycleStopping || st.FencedAt == nil || *st.FencedAt != "2026-12-24T12:05:00Z" {
			t.Fatalf("expected original fencedAt 12:05 preserved, got %+v", st)
		}
		ev := <-sm.ShutdownChan()
		if ev.ExitCode != daemonv1.ExitCodeGracefulStop {
			t.Fatalf("expected exit 0, got %+v", ev)
		}
	})

	// Case 6: Unrequested SIGTERM/SIGINT -> unhealthy/daemon_unhealthy + exit 143/130, cancels
	// active op outside lock, rejects new activity & HTTP Stop (no spoofed 200/deleted_by_caller).
	t.Run("unrequested-signal-exits-143-130-without-spoofing-stop", func(t *testing.T) {
		sm, advance := newClockSM(t, 10*time.Minute, 5*time.Minute)
		opCtx, release, errResp, code := sm.TryAcquireActivity(context.Background(), "upload", "up-sig")
		if code != http.StatusOK || errResp != nil {
			t.Fatalf("acquire failed: %d %+v", code, errResp)
		}
		defer release()

		advance(1 * time.Minute) // 12:01
		sm.TriggerSignalTerminate(ExitCodeSIGTERM)
		select {
		case <-opCtx.Done():
		default:
			t.Fatal("expected SIGTERM to cancel active op")
		}
		st := sm.Status()
		if st.Lifecycle != daemonv1.LifecycleUnhealthy || st.FenceReason == nil || *st.FenceReason != daemonv1.FenceReasonDaemonUnhealthy || st.FencedAt == nil || *st.FencedAt != "2026-12-24T12:01:00Z" {
			t.Fatalf("unexpected status after SIGTERM: %+v", st)
		}
		if _, rErr, rCode := sm.ReadySnapshot(); rCode != http.StatusInternalServerError || rErr == nil || rErr.Code != daemonv1.ErrCodeDaemonUnhealthy {
			t.Fatalf("expected 500 DAEMON_UNHEALTHY on ready, got %d %+v", rCode, rErr)
		}
		if _, _, aErr, aCode := sm.TryAcquireActivity(context.Background(), "upload", "up-after"); aCode != http.StatusInternalServerError || aErr == nil || aErr.Code != daemonv1.ErrCodeDaemonUnhealthy {
			t.Fatalf("expected 500 DAEMON_UNHEALTHY on new activity, got %d %+v", aCode, aErr)
		}
		if fResp, fErr, fCode := sm.IdleFence(); fCode != http.StatusOK || fErr != nil || !fResp.Fenced || fResp.Reason != daemonv1.FenceReasonDaemonUnhealthy {
			t.Fatalf("expected 200 daemon_unhealthy on idle-fence, got %d %+v %+v", fCode, fResp, fErr)
		}
		if _, sErr, sCode := sm.Stop(daemonv1.StopReasonDeletedByCaller, 2*time.Second); sCode != http.StatusInternalServerError || sErr == nil || sErr.Code != daemonv1.ErrCodeDaemonUnhealthy {
			t.Fatalf("expected 500 DAEMON_UNHEALTHY on concurrent/late HTTP Stop, got %d %+v", sCode, sErr)
		}
		ev := <-sm.ShutdownChan()
		if ev.ExitCode != ExitCodeSIGTERM || ev.Reason != "" {
			t.Fatalf("expected exit 143 with empty HTTP stop reason, got %+v", ev)
		}

		// SIGINT exits 130.
		smInt, _ := newClockSM(t, 10*time.Minute, 5*time.Minute)
		smInt.TriggerSignalTerminate(ExitCodeSIGINT)
		if evInt := <-smInt.ShutdownChan(); evInt.ExitCode != ExitCodeSIGINT || evInt.Reason != "" {
			t.Fatalf("expected exit 130 on SIGINT, got %+v", evInt)
		}
	})

	// Case 7: Earlier HTTP Stop (0) or deadline (124) wins over subsequent SIGTERM (143).
	t.Run("earlier-stop-or-deadline-wins-over-late-signal", func(t *testing.T) {
		smStop, advanceStop := newClockSM(t, 10*time.Minute, 5*time.Minute)
		advanceStop(1 * time.Minute)
		if _, errResp, code := smStop.Stop(daemonv1.StopReasonDeletedByCaller, 2*time.Second); code != http.StatusOK || errResp != nil {
			t.Fatalf("stop failed: %d %+v", code, errResp)
		}
		advanceStop(1 * time.Minute)
		smStop.TriggerSignalTerminate(ExitCodeSIGTERM)
		if st := smStop.Status(); st.Lifecycle != daemonv1.LifecycleStopping || *st.FenceReason != daemonv1.FenceReasonExplicitStop {
			t.Fatalf("late signal overwrote HTTP stop: %+v", st)
		}
		if ev := <-smStop.ShutdownChan(); ev.ExitCode != daemonv1.ExitCodeGracefulStop {
			t.Fatalf("expected exit 0 preserved, got %+v", ev)
		}

		smDL, advanceDL := newClockSM(t, 10*time.Minute, 5*time.Minute)
		advanceDL(10 * time.Minute)
		smDL.CheckLocalTimers()
		smDL.TriggerSignalTerminate(ExitCodeSIGTERM)
		if st := smDL.Status(); st.Lifecycle != daemonv1.LifecycleDeadlineExpired || *st.FenceReason != daemonv1.FenceReasonDeadlineExceeded {
			t.Fatalf("late signal overwrote deadline: %+v", st)
		}
		if ev := <-smDL.ShutdownChan(); ev.ExitCode != daemonv1.ExitCodeDeadlineExceeded {
			t.Fatalf("expected exit 124 preserved, got %+v", ev)
		}
	})
}
