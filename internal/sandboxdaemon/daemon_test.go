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
	if ready.WorkspacePreexisting || ready.Lifecycle != daemonv1.LifecycleRunning {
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
	resp, _ = doReq(t, goodClient, http.MethodPost, addr, "/v1/execs", goodHeaders, "{}")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unimplemented A5 route, got %d", resp.StatusCode)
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
