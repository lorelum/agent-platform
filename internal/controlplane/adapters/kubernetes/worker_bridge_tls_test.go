package k8s

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

type probeTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func newProbeTestClock(t time.Time) *probeTestClock { return &probeTestClock{now: t} }

func (c *probeTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *probeTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type probeSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *probeSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *probeSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type probeWorkerFixture struct {
	operator     *Client
	secrets      func(context.Context, *corev1.Secret) error
	clock        *probeTestClock
	logs         *probeSyncBuffer
	clientCA     bridgeTestCertificate
	workerCA     bridgeTestCertificate
	dns          string
	podUID       string
	workerID     string
	workerLeaf   *x509.Certificate
	target       *bridgeTarget
	secretGets   *atomic.Int32
	onSecretGet  func() error
	bridgeHandsh *atomic.Int32
	termHandsh   *atomic.Int32
	skillsHandsh *atomic.Int32
	mu           sync.Mutex
	lastBridge   []byte
	lastTerminal []byte
	lastSkills   []byte
}

func newProbeWorkerFixture(t *testing.T, baseNow time.Time, initialProbeTTL time.Duration) (*probeWorkerFixture, bridgeTestCertificate, *corev1.Secret) {
	t.Helper()
	ctx := context.Background()
	operator, cs := newFakeOperator(t)
	clock := newProbeTestClock(baseNow)

	workerCA := makeBridgeCertificateWithTTL(t, "worker-root", nil, 180*24*time.Hour)
	clientCA := makeBridgeCertificateWithTTL(t, "client-root", nil, 180*24*time.Hour)
	probe1 := makeBridgeCertificateWithTTL(t, "probe-v1", &clientCA, initialProbeTTL)

	secretsClient := cs.CoreV1().Secrets("agents")
	for name, data := range map[string]map[string][]byte{
		"paseo-worker-ca":    {corev1.TLSCertKey: workerCA.certPEM, corev1.TLSPrivateKeyKey: workerCA.keyPEM},
		"paseo-worker-probe": {corev1.TLSCertKey: probe1.certPEM, corev1.TLSPrivateKeyKey: probe1.keyPEM, "ca.crt": clientCA.certPEM},
	} {
		if _, err := secretsClient.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name}, Data: data}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	if err := operator.ConfigureWorkerBridge(ctx, WorkerBridgeTLSRefs{WorkerCASecret: "paseo-worker-ca", ProbeSecret: "paseo-worker-probe"}); err != nil {
		t.Fatal(err)
	}

	var logs probeSyncBuffer
	operator.bridge.probeMu.Lock()
	operator.bridge.now = clock.Now
	operator.bridge.probeRefreshInterval = 30 * time.Second
	operator.bridge.probeFailureCooldown = 10 * time.Second
	operator.bridge.probeNextRefresh = clock.Now().Add(30 * time.Second)
	operator.bridge.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	operator.bridge.probeMu.Unlock()

	var secretGets atomic.Int32
	var fx *probeWorkerFixture
	cs.PrependReactor("get", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.GetAction).GetName() == "paseo-worker-probe" {
			secretGets.Add(1)
			if fx != nil && fx.onSecretGet != nil {
				if err := fx.onSecretGet(); err != nil {
					return true, nil, err
				}
			}
		}
		return false, nil, nil
	})

	workerID := "ctr-000000000001"
	podUID := "pod-probe-1"
	dns := workerID + ".agents.svc.cluster.local"
	workerData, err := operator.bridge.issue(podUID, dns, baseNow)
	if err != nil {
		t.Fatal(err)
	}
	workerLeaf, err := operator.bridge.projectedLeaf(&corev1.Secret{Data: workerData}, podUID, dns)
	if err != nil {
		t.Fatal(err)
	}
	workerPair, err := tls.X509KeyPair(workerData[bridgeCertKey], workerData[bridgePrivateKey])
	if err != nil {
		t.Fatal(err)
	}
	clientRoots := x509.NewCertPool()
	if !clientRoots.AppendCertsFromPEM(clientCA.certPEM) {
		t.Fatal("append client CA")
	}

	fx = &probeWorkerFixture{
		operator:     operator,
		clock:        clock,
		logs:         &logs,
		clientCA:     clientCA,
		workerCA:     workerCA,
		dns:          dns,
		podUID:       podUID,
		workerID:     workerID,
		workerLeaf:   workerLeaf,
		target:       targetForPod(podUID, dns),
		secretGets:   &secretGets,
		bridgeHandsh: &atomic.Int32{},
		termHandsh:   &atomic.Int32{},
		skillsHandsh: &atomic.Int32{},
		secrets: func(ctx context.Context, sec *corev1.Secret) error {
			_, err := secretsClient.Update(ctx, sec, metav1.UpdateOptions{})
			return err
		},
	}

	bridgeServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer := r.TLS.PeerCertificates[0].Raw
		if r.Method == http.MethodHead && r.URL.Path == "/v1/skills" && r.URL.Query().Get("podUid") == podUID {
			fx.skillsHandsh.Add(1)
			fx.mu.Lock()
			fx.lastSkills = bytes.Clone(peer)
			fx.mu.Unlock()
			w.Header().Set("X-AP-Worker-Pod-UID", podUID)
			w.Header().Set("X-AP-Worker-Skills-Version", "1")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		fx.bridgeHandsh.Add(1)
		fx.mu.Lock()
		fx.lastBridge = bytes.Clone(peer)
		fx.mu.Unlock()
		http.NotFound(w, r)
	}))
	bridgeServer.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{workerPair},
		ClientCAs:    clientRoots,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		Time:         clock.Now,
	}
	bridgeServer.StartTLS()
	t.Cleanup(bridgeServer.Close)

	terminalServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead || r.URL.Path != "/v1/terminal" || r.Header.Get("X-AP-Worker-ID") != workerID || r.Header.Get("X-AP-Pod-UID") != podUID {
			http.NotFound(w, r)
			return
		}
		fx.termHandsh.Add(1)
		fx.mu.Lock()
		fx.lastTerminal = bytes.Clone(r.TLS.PeerCertificates[0].Raw)
		fx.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	terminalServer.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{workerPair},
		ClientCAs:    clientRoots,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		Time:         clock.Now,
	}
	terminalServer.StartTLS()
	t.Cleanup(terminalServer.Close)

	bridgeAddr := bridgeServer.Listener.Addr().String()
	terminalAddr := terminalServer.Listener.Addr().String()
	operator.bridgeDial = func(ctx context.Context, network, address string) (net.Conn, error) {
		switch address {
		case net.JoinHostPort(dns, strconv.Itoa(bridgePort)):
			return (&net.Dialer{}).DialContext(ctx, network, bridgeAddr)
		case net.JoinHostPort(dns, strconv.Itoa(terminalPort)):
			return (&net.Dialer{}).DialContext(ctx, network, terminalAddr)
		default:
			return nil, fmt.Errorf("unexpected dial address %s", address)
		}
	}

	probeSecret, err := secretsClient.Get(ctx, "paseo-worker-probe", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	secretGets.Store(0)
	return fx, probe1, probeSecret
}

func (fx *probeWorkerFixture) waitProbeRefresh(t *testing.T) {
	t.Helper()
	fx.operator.bridge.probeMu.Lock()
	flight := fx.operator.bridge.probeFlight
	fx.operator.bridge.probeMu.Unlock()
	if flight == nil {
		return
	}
	select {
	case <-flight.done:
	case <-time.After(3 * time.Second):
		t.Fatal("async probe refresh did not finish")
	}
}

func (fx *probeWorkerFixture) assertAllThreeUseCert(t *testing.T, ctx context.Context, want bridgeTestCertificate) {
	t.Helper()
	if _, err := fx.operator.probeWorker(ctx, fx.target, fx.workerLeaf, fx.operator.bridgeDial); err != nil {
		t.Fatalf("probeWorker failed: %v", err)
	}
	if !fx.operator.WorkerTerminalAvailable(ctx, fx.workerID, fx.podUID, fx.dns) {
		t.Fatal("WorkerTerminalAvailable = false, want true")
	}
	if !fx.operator.WorkerSkillsAvailable(ctx, fx.podUID, fx.dns) {
		t.Fatal("WorkerSkillsAvailable = false, want true")
	}
	fx.mu.Lock()
	defer fx.mu.Unlock()
	if !bytes.Equal(fx.lastBridge, want.cert.Raw) {
		t.Fatal("probeWorker did not present expected client certificate")
	}
	if !bytes.Equal(fx.lastTerminal, want.cert.Raw) {
		t.Fatal("WorkerTerminalAvailable did not present expected client certificate")
	}
	if !bytes.Equal(fx.lastSkills, want.cert.Raw) {
		t.Fatal("WorkerSkillsAvailable did not present expected client certificate")
	}
}

func TestWorkerProbeTLSHotReloadFailureKeepOldAndRecovery(t *testing.T) {
	ctx := context.Background()
	baseNow := time.Now().UTC().Truncate(time.Second)
	fx, probe1, sec := newProbeWorkerFixture(t, baseNow, 2*time.Hour)

	probe2 := makeBridgeCertificateWithTTL(t, "probe-v2", &fx.clientCA, 3*time.Hour)
	probe3 := makeBridgeCertificateWithTTL(t, "probe-v3", &fx.clientCA, 24*time.Hour)
	rogueCA := makeBridgeCertificateWithTTL(t, "rogue-client-ca", nil, 30*24*time.Hour)
	rogueProbe := makeBridgeCertificateWithTTL(t, "probe-rogue", &rogueCA, 24*time.Hour)

	// 1. Initial cached snapshot works across Bridge, Terminal, Skills with 0 extra Secret GETs.
	fx.assertAllThreeUseCert(t, ctx, probe1)
	if gets := fx.secretGets.Load(); gets != 0 {
		t.Fatalf("expected 0 Secret GETs inside initial refresh window, got %d", gets)
	}

	// 2. Rotate Secret to probe2 without restarting CP -> due refresh runs asynchronously and next handshakes adopt probe2.
	sec = sec.DeepCopy()
	sec.Data[corev1.TLSCertKey] = probe2.certPEM
	sec.Data[corev1.TLSPrivateKeyKey] = probe2.keyPEM
	if err := fx.secrets(ctx, sec); err != nil {
		t.Fatal(err)
	}
	fx.clock.Advance(31 * time.Second)
	if _, err := fx.operator.probeWorker(ctx, fx.target, fx.workerLeaf, fx.operator.bridgeDial); err != nil {
		t.Fatalf("triggering probeWorker failed: %v", err)
	}
	fx.waitProbeRefresh(t)
	fx.assertAllThreeUseCert(t, ctx, probe2)
	if gets := fx.secretGets.Load(); gets != 1 {
		t.Fatalf("expected exactly 1 Secret GET on rotation refresh, got %d", gets)
	}

	// 3. Old valid (probe2) + invalid replacements (CA change, rogue leaf, key mismatch, chained cert) -> keep probe2 + warn.
	badMaterials := []struct {
		name string
		data map[string][]byte
	}{
		{
			name: "switched signing CA",
			data: map[string][]byte{corev1.TLSCertKey: rogueProbe.certPEM, corev1.TLSPrivateKeyKey: rogueProbe.keyPEM, "ca.crt": rogueCA.certPEM},
		},
		{
			name: "leaf signed by rogue CA with original ca.crt",
			data: map[string][]byte{corev1.TLSCertKey: rogueProbe.certPEM, corev1.TLSPrivateKeyKey: rogueProbe.keyPEM, "ca.crt": fx.clientCA.certPEM},
		},
		{
			name: "key pair mismatch",
			data: map[string][]byte{corev1.TLSCertKey: probe3.certPEM, corev1.TLSPrivateKeyKey: probe2.keyPEM, "ca.crt": fx.clientCA.certPEM},
		},
		{
			name: "non-single leaf chain",
			data: map[string][]byte{corev1.TLSCertKey: append(bytes.Clone(probe3.certPEM), fx.clientCA.certPEM...), corev1.TLSPrivateKeyKey: probe3.keyPEM, "ca.crt": fx.clientCA.certPEM},
		},
	}
	for _, tc := range badMaterials {
		bad := sec.DeepCopy()
		bad.Data = tc.data
		if err := fx.secrets(ctx, bad); err != nil {
			t.Fatal(err)
		}
		fx.clock.Advance(31 * time.Second)
		if _, err := fx.operator.probeWorker(ctx, fx.target, fx.workerLeaf, fx.operator.bridgeDial); err != nil {
			t.Fatalf("%s: probeWorker should keep valid probe2: %v", tc.name, err)
		}
		fx.waitProbeRefresh(t)
		fx.assertAllThreeUseCert(t, ctx, probe2)
	}
	logOutput := fx.logs.String()
	if !strings.Contains(logOutput, "keeping current valid certificate") {
		t.Fatalf("expected warning log when keeping valid probe cert, got: %s", logOutput)
	}
	if strings.Contains(logOutput, "BEGIN PRIVATE KEY") || strings.Contains(logOutput, "BEGIN CERTIFICATE") {
		t.Fatalf("credential material leaked into probe logs: %s", logOutput)
	}

	// 4. Advance clock past probe2 expiration while Secret remains broken -> all three probes fail WITHOUT dialing with expired cert.
	fx.clock.Advance(4 * time.Hour)
	bridgeBefore := fx.bridgeHandsh.Load()
	termBefore := fx.termHandsh.Load()
	skillsBefore := fx.skillsHandsh.Load()
	getsBeforeFailureStorm := fx.secretGets.Load()

	for range 15 {
		if workerInvalid, err := fx.operator.probeWorker(ctx, fx.target, fx.workerLeaf, fx.operator.bridgeDial); err == nil || workerInvalid {
			t.Fatalf("probeWorker must fail without marking Worker invalid when CP probe cert is expired: workerInvalid=%v err=%v", workerInvalid, err)
		}
		if fx.operator.WorkerTerminalAvailable(ctx, fx.workerID, fx.podUID, fx.dns) {
			t.Fatal("WorkerTerminalAvailable must return false when no valid probe cert exists")
		}
		if fx.operator.WorkerSkillsAvailable(ctx, fx.podUID, fx.dns) {
			t.Fatal("WorkerSkillsAvailable must return false when no valid probe cert exists")
		}
	}
	if fx.bridgeHandsh.Load() != bridgeBefore || fx.termHandsh.Load() != termBefore || fx.skillsHandsh.Load() != skillsBefore {
		t.Fatalf("expired probe cert must never be used to handshake: bridge=%d->%d term=%d->%d skills=%d->%d",
			bridgeBefore, fx.bridgeHandsh.Load(), termBefore, fx.termHandsh.Load(), skillsBefore, fx.skillsHandsh.Load())
	}
	if delta := fx.secretGets.Load() - getsBeforeFailureStorm; delta != 1 {
		t.Fatalf("failure cooldown must bound Secret GETs across 45 failed probes: got %d, want 1", delta)
	}

	// 5. Restore valid Secret (probe3) -> after cooldown, all three probes automatically recover without restarting CP.
	fixed := sec.DeepCopy()
	fixed.Data = map[string][]byte{
		corev1.TLSCertKey:       probe3.certPEM,
		corev1.TLSPrivateKeyKey: probe3.keyPEM,
		"ca.crt":                fx.clientCA.certPEM,
	}
	if err := fx.secrets(ctx, fixed); err != nil {
		t.Fatal(err)
	}
	fx.clock.Advance(11 * time.Second)
	fx.assertAllThreeUseCert(t, ctx, probe3)

	// 6. Existing Pod UID and projected leaf match enforcement stays intact after reload.
	wrongLeafData, err := fx.operator.bridge.issue(fx.podUID, fx.dns, baseNow)
	if err != nil {
		t.Fatal(err)
	}
	wrongLeaf, err := fx.operator.bridge.projectedLeaf(&corev1.Secret{Data: wrongLeafData}, fx.podUID, fx.dns)
	if err != nil {
		t.Fatal(err)
	}
	if workerInvalid, err := fx.operator.probeWorker(ctx, fx.target, wrongLeaf, fx.operator.bridgeDial); !errors.Is(err, errBridgePodChanged) || !workerInvalid {
		t.Fatalf("probeWorker with mismatched projected leaf = (workerInvalid=%v, err=%v), want (true, errBridgePodChanged)", workerInvalid, err)
	}
	if fx.operator.WorkerTerminalAvailable(ctx, fx.workerID, "pod-wrong-uid", fx.dns) {
		t.Fatal("WorkerTerminalAvailable must still reject mismatched Worker Pod UID")
	}
	if fx.operator.WorkerSkillsAvailable(ctx, "pod-wrong-uid", fx.dns) {
		t.Fatal("WorkerSkillsAvailable must still reject mismatched Worker Pod UID")
	}
}

func TestWorkerProbeTLSAsyncNonBlockingDuringBlockedGetAndConcurrency(t *testing.T) {
	ctx := context.Background()
	baseNow := time.Now().UTC().Truncate(time.Second)
	fx, probe1, sec := newProbeWorkerFixture(t, baseNow, 2*time.Hour)
	probe2 := makeBridgeCertificateWithTTL(t, "probe-v2-concurrent", &fx.clientCA, 6*time.Hour)
	probe3 := makeBridgeCertificateWithTTL(t, "probe-v3-recovery", &fx.clientCA, 24*time.Hour)

	sec = sec.DeepCopy()
	sec.Data[corev1.TLSCertKey] = probe2.certPEM
	sec.Data[corev1.TLSPrivateKeyKey] = probe2.keyPEM
	if err := fx.secrets(ctx, sec); err != nil {
		t.Fatal(err)
	}

	var hookMu sync.Mutex
	var entered chan struct{}
	var release chan struct{}
	var blockOnce *sync.Once
	var apiErr error

	armBlock := func() (chan struct{}, chan struct{}) {
		e := make(chan struct{})
		r := make(chan struct{})
		once := &sync.Once{}
		hookMu.Lock()
		entered, release, blockOnce = e, r, once
		hookMu.Unlock()
		return e, r
	}
	closeOnce := func(ch chan struct{}) {
		if ch == nil {
			return
		}
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
	fx.onSecretGet = func() error {
		hookMu.Lock()
		e, r, once, err := entered, release, blockOnce, apiErr
		hookMu.Unlock()
		if once != nil {
			once.Do(func() {
				close(e)
				<-r
			})
		}
		return err
	}
	t.Cleanup(func() {
		hookMu.Lock()
		r := release
		hookMu.Unlock()
		closeOnce(r)
		fx.waitProbeRefresh(t)
	})

	// A. While old snapshot (probe1) is valid and Secret GET is blocked, all three real probe paths
	// succeed immediately using probe1 without exhausting their 1s/4s timeouts; once GET finishes,
	// subsequent handshakes adopt probe2 with only 1 Secret GET total.
	entered1, release1 := armBlock()
	fx.clock.Advance(31 * time.Second)
	fx.secretGets.Store(0)

	// Trigger async refresh using a short caller ctx that returns immediately; the async GET must outlive it.
	triggerCtx, triggerCancel := context.WithTimeout(ctx, 100*time.Millisecond)
	start := time.Now()
	if !fx.operator.WorkerTerminalAvailable(triggerCtx, fx.workerID, fx.podUID, fx.dns) {
		triggerCancel()
		t.Fatal("WorkerTerminalAvailable failed while old snapshot was valid and GET blocked")
	}
	triggerCancel()
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("valid-snapshot probe blocked %v on Secret GET", elapsed)
	}

	select {
	case <-entered1:
	case <-time.After(3 * time.Second):
		t.Fatal("due refresh did not launch async Secret GET")
	}

	// Run 12 concurrent real Bridge, Terminal, and Skills probes while Secret GET remains blocked.
	const workers = 12
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := range workers {
		i := i
		wg.Go(func() {
			switch i % 3 {
			case 0:
				if _, err := fx.operator.probeWorker(ctx, fx.target, fx.workerLeaf, fx.operator.bridgeDial); err != nil {
					errCh <- fmt.Errorf("bridge %d during blocked GET: %w", i, err)
				}
			case 1:
				if !fx.operator.WorkerTerminalAvailable(ctx, fx.workerID, fx.podUID, fx.dns) {
					errCh <- fmt.Errorf("terminal %d unavailable during blocked GET", i)
				}
			case 2:
				if !fx.operator.WorkerSkillsAvailable(ctx, fx.podUID, fx.dns) {
					errCh <- fmt.Errorf("skills %d unavailable during blocked GET", i)
				}
			}
		})
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	fx.assertAllThreeUseCert(t, ctx, probe1)
	if gets := fx.secretGets.Load(); gets != 1 {
		t.Fatalf("concurrent probes during blocked async GET issued %d Secret GETs, want 1", gets)
	}

	// Unblock Secret GET and wait for completion -> all three probes now present probe2.
	closeOnce(release1)
	fx.waitProbeRefresh(t)
	fx.assertAllThreeUseCert(t, ctx, probe2)
	if gets := fx.secretGets.Load(); gets != 1 {
		t.Fatalf("after async refresh completed, Secret GETs = %d, want 1", gets)
	}

	// B. Sustained API failure while old snapshot (probe2) is valid -> all 54 concurrent probes succeed with probe2 and Secret GETs == 1.
	hookMu.Lock()
	entered, release, blockOnce = nil, nil, nil
	apiErr = apierrors.NewServiceUnavailable("apiserver unavailable")
	hookMu.Unlock()
	fx.clock.Advance(31 * time.Second)
	fx.secretGets.Store(0)

	var validFailWG sync.WaitGroup
	validFailErrs := make(chan error, 54)
	for i := range 18 {
		i := i
		validFailWG.Go(func() {
			if _, err := fx.operator.probeWorker(ctx, fx.target, fx.workerLeaf, fx.operator.bridgeDial); err != nil {
				validFailErrs <- fmt.Errorf("bridge %d failed while old probe2 still valid: %w", i, err)
			}
			if !fx.operator.WorkerTerminalAvailable(ctx, fx.workerID, fx.podUID, fx.dns) {
				validFailErrs <- fmt.Errorf("terminal %d failed while old probe2 still valid", i)
			}
			if !fx.operator.WorkerSkillsAvailable(ctx, fx.podUID, fx.dns) {
				validFailErrs <- fmt.Errorf("skills %d failed while old probe2 still valid", i)
			}
		})
	}
	validFailWG.Wait()
	close(validFailErrs)
	for err := range validFailErrs {
		t.Fatal(err)
	}
	fx.waitProbeRefresh(t)
	if gets := fx.secretGets.Load(); gets != 1 {
		t.Fatalf("54 concurrent probes during sustained API failure (old valid) performed %d Secret GETs, want 1", gets)
	}
	fx.assertAllThreeUseCert(t, ctx, probe2)

	// C. Sustained API failure after probe2 expires -> all 54 concurrent probes MUST fail, 0 expired handshakes, Secret GETs == 1.
	fx.clock.Advance(8 * time.Hour)
	fx.secretGets.Store(0)
	bridgeBefore := fx.bridgeHandsh.Load()
	termBefore := fx.termHandsh.Load()
	skillsBefore := fx.skillsHandsh.Load()

	var expiredFailWG sync.WaitGroup
	expiredFailErrs := make(chan error, 54)
	for i := range 18 {
		i := i
		expiredFailWG.Go(func() {
			if workerInvalid, err := fx.operator.probeWorker(ctx, fx.target, fx.workerLeaf, fx.operator.bridgeDial); err == nil || workerInvalid {
				expiredFailErrs <- fmt.Errorf("bridge %d unexpectedly succeeded or marked worker invalid with expired probe2: workerInvalid=%v err=%v", i, workerInvalid, err)
			}
			if fx.operator.WorkerTerminalAvailable(ctx, fx.workerID, fx.podUID, fx.dns) {
				expiredFailErrs <- fmt.Errorf("terminal %d unexpectedly succeeded with expired probe2", i)
			}
			if fx.operator.WorkerSkillsAvailable(ctx, fx.podUID, fx.dns) {
				expiredFailErrs <- fmt.Errorf("skills %d unexpectedly succeeded with expired probe2", i)
			}
		})
	}
	expiredFailWG.Wait()
	close(expiredFailErrs)
	for err := range expiredFailErrs {
		t.Fatal(err)
	}
	if fx.bridgeHandsh.Load() != bridgeBefore || fx.termHandsh.Load() != termBefore || fx.skillsHandsh.Load() != skillsBefore {
		t.Fatalf("expired probe2 must never reach Worker servers: bridge=%d->%d term=%d->%d skills=%d->%d",
			bridgeBefore, fx.bridgeHandsh.Load(), termBefore, fx.termHandsh.Load(), skillsBefore, fx.skillsHandsh.Load())
	}
	if gets := fx.secretGets.Load(); gets != 1 {
		t.Fatalf("54 concurrent probes during sustained API failure (old expired) performed %d Secret GETs, want 1", gets)
	}

	// D. Expired snapshot + blocked recovery GET: short-deadline caller fails at its own deadline,
	// while concurrent callers coalesce onto 1 GET and recover with probe3 once unblocked.
	fixed := sec.DeepCopy()
	fixed.Data[corev1.TLSCertKey] = probe3.certPEM
	fixed.Data[corev1.TLSPrivateKeyKey] = probe3.keyPEM
	if err := fx.secrets(ctx, fixed); err != nil {
		t.Fatal(err)
	}
	hookMu.Lock()
	apiErr = nil
	hookMu.Unlock()
	entered2, release2 := armBlock()
	fx.clock.Advance(11 * time.Second)
	fx.secretGets.Store(0)

	var recoverWG sync.WaitGroup
	recoverErrs := make(chan error, workers)
	for i := range workers {
		i := i
		recoverWG.Go(func() {
			switch i % 3 {
			case 0:
				if _, err := fx.operator.probeWorker(ctx, fx.target, fx.workerLeaf, fx.operator.bridgeDial); err != nil {
					recoverErrs <- fmt.Errorf("bridge %d recovery: %w", i, err)
				}
			case 1:
				if !fx.operator.WorkerTerminalAvailable(ctx, fx.workerID, fx.podUID, fx.dns) {
					recoverErrs <- fmt.Errorf("terminal %d recovery unavailable", i)
				}
			case 2:
				if !fx.operator.WorkerSkillsAvailable(ctx, fx.podUID, fx.dns) {
					recoverErrs <- fmt.Errorf("skills %d recovery unavailable", i)
				}
			}
		})
	}

	select {
	case <-entered2:
	case <-time.After(3 * time.Second):
		t.Fatal("expired-snapshot concurrent probes did not trigger recovery Secret GET")
	}

	shortCtx, shortCancel := context.WithTimeout(ctx, 40*time.Millisecond)
	shortStart := time.Now()
	_, shortErr := fx.operator.probeCertificate(shortCtx)
	shortCancel()
	if !errors.Is(shortErr, context.DeadlineExceeded) {
		t.Fatalf("short-deadline caller err = %v, want context.DeadlineExceeded", shortErr)
	}
	if elapsed := time.Since(shortStart); elapsed > 500*time.Millisecond {
		t.Fatalf("short-deadline caller blocked %v past its own timeout", elapsed)
	}

	closeOnce(release2)
	recoverWG.Wait()
	close(recoverErrs)
	for err := range recoverErrs {
		t.Fatal(err)
	}
	if gets := fx.secretGets.Load(); gets != 1 {
		t.Fatalf("12 concurrent expired-recovery probes + 1 timed-out caller performed %d Secret GETs, want 1", gets)
	}
	fx.assertAllThreeUseCert(t, ctx, probe3)
}
