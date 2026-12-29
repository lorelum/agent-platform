package k8s

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes/k8stest/sandboxpki"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
	"github.com/lorelum/agent-platform/internal/sandboxdaemon"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func setupLiveA4AdapterAndDaemon(t *testing.T, limits *sandboxdaemon.StreamLimits) (*SandboxAdapter, *fake.Clientset, sandboxdaemon.Layout, time.Time) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	deadlineAt := now.Add(30 * time.Minute)

	sSecret, cSecret := sandboxpki.TrustSecrets(t, "agents", false, 48*time.Hour, 48*time.Hour, 48*time.Hour)
	cs := fake.NewSimpleClientset(sSecret, cSecret)
	cs.PrependReactor("create", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		sec := a.(k8stesting.CreateAction).GetObject().(*corev1.Secret)
		if sec.UID == "" {
			sec.UID = "sec-uid-a4"
		}
		return false, nil, nil
	})
	adapter, err := newSandboxAdapter(cs, cs, "agents", "ap-sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.ConfigureSandboxTLS(ctx, SandboxTLSRefs{
		ServerCASecret: sSecret.Name,
		ClientSecret:   cSecret.Name,
	}); err != nil {
		t.Fatal(err)
	}

	const testCreationID = "0123456789abcdef0123456789abcdef"
	secRes := adapter.CreateSecret(ctx, testSandboxID, testCreationID, deadlineAt, "")
	if secRes.Outcome != sandbox.OpSucceeded {
		t.Fatalf("create instance secret: %+v", secRes)
	}
	instSec, err := cs.CoreV1().Secrets("ap-sandbox").Get(ctx, secRes.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	tlsDir := t.TempDir()
	for _, k := range []string{daemonv1.TLSCertFile, daemonv1.TLSKeyFile, daemonv1.TLSClientCAFile} {
		if err := os.WriteFile(filepath.Join(tlsDir, k), instSec.Data[k], 0o600); err != nil {
			t.Fatal(err)
		}
	}

	workRoot := filepath.Join(t.TempDir(), "work")
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(workRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		t.Fatal(err)
	}
	layout := sandboxdaemon.NewLayout(workRoot, stateDir)
	if err := layout.CheckStartup(); err != nil {
		t.Fatal(err)
	}
	sm, err := sandboxdaemon.NewStateMachine(sandboxdaemon.StateConfig{
		SandboxID:   testSandboxID,
		PodUID:      testPodUID,
		WorkRoot:    workRoot,
		DeadlineAt:  deadlineAt,
		IdleTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := sandboxdaemon.NewServer(sandboxdaemon.ServerConfig{
		ListenAddr: "127.0.0.1:0",
		TLSDir:     tlsDir,
		State:      sm,
		Layout:     layout,
		Limits:     limits,
	})
	if err != nil {
		t.Fatal(err)
	}
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsLn := tls.NewListener(rawLn, srv.HTTPServer().TLSConfig)
	go func() { _ = srv.HTTPServer().Serve(tlsLn) }()
	t.Cleanup(func() {
		sCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.HTTPServer().Shutdown(sCtx)
	})
	adapter.daemonPortOverride = rawLn.Addr().(*net.TCPAddr).Port

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sbx-" + testSandboxID,
			Namespace: "ap-sandbox",
			UID:       types.UID(testPodUID),
			Labels:    SandboxOwnershipLabels(testSandboxID),
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			PodIP: "127.0.0.1",
		},
	}
	if _, err := cs.CoreV1().Pods("ap-sandbox").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	return adapter, cs, layout, deadlineAt
}

type trickleReader struct {
	data     []byte
	offset   int
	chunkSz  int
	interval time.Duration
	first    bool
}

func (r *trickleReader) Read(p []byte) (int, error) {
	if r.offset >= len(r.data) {
		return 0, io.EOF
	}
	if r.first {
		r.first = false
	} else {
		time.Sleep(r.interval)
	}
	n := r.chunkSz
	if n > len(p) {
		n = len(p)
	}
	if rem := len(r.data) - r.offset; n > rem {
		n = rem
	}
	copy(p[:n], r.data[r.offset:r.offset+n])
	r.offset += n
	return n, nil
}

func TestSandboxRuntimeStreamingExceedsOld5s10sTimeoutsWithoutBlockingControlRPC(t *testing.T) {
	rt, cs, layout, deadlineAt := setupLiveA4AdapterAndDaemon(t, nil)
	ctx := context.Background()

	// Build a valid tar.gz directory archive (~22 chunks * 500ms = ~11s > old 5s K8s AND > old 10s daemon timeouts).
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	payload := bytes.Repeat([]byte("slow-stream-progress-payload-0123456789\n"), 200)
	if err := tw.WriteHeader(&tar.Header{
		Name:     "data.txt",
		Typeflag: tar.TypeReg,
		Mode:     0o644,
		Size:     int64(len(payload)),
		ModTime:  time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	archive := buf.Bytes()
	sum := sha256.Sum256(archive)
	archiveSHA := hex.EncodeToString(sum[:])

	chunks := 22
	chunkSz := (len(archive) + chunks - 1) / chunks
	tr := &trickleReader{data: archive, chunkSz: chunkSz, interval: 500 * time.Millisecond, first: true}

	type uploadRes struct {
		state  daemonv1.UploadState
		status int
		err    error
	}
	resCh := make(chan uploadRes, 1)
	start := time.Now()
	go func() {
		st, code, err := rt.StreamUpload(ctx, sandbox.UploadStreamRequest{
			SandboxID:        testSandboxID,
			ExpectedPodUID:   testPodUID,
			UploadKey:        "up-slow-11s",
			Mode:             daemonv1.UploadModeDirectory,
			Target:           "/work/workspace",
			ContentSHA256:    archiveSHA,
			ContentType:      daemonv1.ContentTypeGzip,
			UploadDeadlineAt: deadlineAt,
			MaxDuration:      30 * time.Second,
			IdleTimeout:      30 * time.Second,
			Body:             tr,
		})
		resCh <- uploadRes{st, code, err}
	}()

	// Wait until upload is actively streaming, then verify control RPC /v1/status stays fast (<1s).
	time.Sleep(1500 * time.Millisecond)
	rpcStart := time.Now()
	stResp, err := rt.GetDaemonStatus(ctx, testSandboxID, testPodUID)
	rpcDur := time.Since(rpcStart)
	if err != nil {
		t.Fatalf("control RPC GetDaemonStatus failed during slow upload: %v", err)
	}
	if rpcDur > 2*time.Second {
		t.Fatalf("slow upload stalled control RPC: took %v", rpcDur)
	}
	if stResp.ActiveOp == nil || stResp.ActiveOp.Kind != daemonv1.ActiveOpKindUpload {
		t.Fatalf("expected active upload in control status, got %+v", stResp.ActiveOp)
	}

	res := <-resCh
	elapsed := time.Since(start)
	if res.err != nil || res.status != http.StatusCreated || res.state.Status != daemonv1.UploadStatusCommitted {
		t.Fatalf("slow streaming upload across >10s failed after %v: status=%d state=%+v err=%v", elapsed, res.status, res.state, res.err)
	}
	if elapsed < 10*time.Second {
		t.Fatalf("expected streaming transfer >10s to prove old 5s/10s limits are bypassed, elapsed=%v", elapsed)
	}

	gotBytes, err := os.ReadFile(filepath.Join(layout.Workspace, "data.txt"))
	if err != nil || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("uploaded file mismatch after slow transfer: err=%v len=%d", err, len(gotBytes))
	}

	// Verify GetUpload & FenceUploadAbsent over real mTLS.
	gotUp, err := rt.GetUpload(ctx, testSandboxID, testPodUID, "up-slow-11s", true)
	if err != nil || gotUp.Status != daemonv1.UploadStatusCommitted {
		t.Fatalf("GetUpload failed: %+v err=%v", gotUp, err)
	}
	fenceExisted, err := rt.FenceUploadAbsent(ctx, testSandboxID, testPodUID, "up-slow-11s", true)
	if err != nil || !fenceExisted.Existed || fenceExisted.Fenced {
		t.Fatalf("FenceUploadAbsent for existing upload failed: %+v err=%v", fenceExisted, err)
	}

	// Verify streaming export over real mTLS and full body read lifecycle.
	expStream, err := rt.StreamExport(ctx, testSandboxID, testPodUID, []byte(`{"paths":["workspace/data.txt"]}`), 30*time.Second, 30*time.Second)
	if err != nil {
		t.Fatalf("StreamExport failed: %v", err)
	}
	expBytes, err := io.ReadAll(expStream.Body)
	closeErr := expStream.Body.Close()
	if err != nil || closeErr != nil || !bytes.Contains(expBytes, []byte(`"complete":true`)) {
		t.Fatalf("StreamExport body read failed: len=%d err=%v closeErr=%v", len(expBytes), err, closeErr)
	}

	// Verify UID mismatch in K8s is rejected before dialing daemon.
	podObj, _ := cs.CoreV1().Pods("ap-sandbox").Get(ctx, "sbx-"+testSandboxID, metav1.GetOptions{})
	podObj.UID = types.UID(testOtherPodUID)
	_, _ = cs.CoreV1().Pods("ap-sandbox").Update(ctx, podObj, metav1.UpdateOptions{})

	if _, _, err := rt.StreamUpload(ctx, sandbox.UploadStreamRequest{
		SandboxID: testSandboxID, ExpectedPodUID: testPodUID, UploadKey: "up-wrong-uid",
		Mode: daemonv1.UploadModeFile, Target: "/work/workspace/x.txt",
		ContentSHA256: archiveSHA, ContentType: daemonv1.ContentTypeOctetStream,
		UploadDeadlineAt: deadlineAt, Body: bytes.NewReader([]byte("x")),
	}); !errors.Is(err, sandbox.ErrRuntimePodUIDMismatch) || !errors.Is(err, sandbox.ErrRuntimePreDialFailed) {
		t.Fatalf("expected pre-dial ErrRuntimePodUIDMismatch before dial, got %v", err)
	}
}

// TestSandboxRuntimeDirectionalUploadIdleMultiplesAndStall directly verifies the root-cause
// fix for long-running uploads (e.g. 32s upload sending chunks every 8s > 30s idle):
//   - Sustained upload taking ~5x IdleTimeout (2.0s vs 400ms idle) MUST succeed (201 Created),
//     proving read-direction response wait does NOT falsely trigger 1x IdleTimeout while body writes progress.
//   - A stalled upload exceeding IdleTimeout (650ms > 400ms) MUST fail cleanly.
//   - An early 409 response while body is still streaming MUST return cleanly without leaking writeLoop.
func TestSandboxRuntimeDirectionalUploadIdleMultiplesAndStall(t *testing.T) {
	const shortIdle = 400 * time.Millisecond
	rt, _, layout, deadlineAt := setupLiveA4AdapterAndDaemon(t, &sandboxdaemon.StreamLimits{
		UploadIdleTimeout: shortIdle,
		ExportIdleTimeout: shortIdle,
	})
	ctx := context.Background()

	// 1. Sustained upload lasting ~2.0s (= 5x shortIdle) with chunks every 200ms (< 400ms idle) MUST succeed!
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	payload := bytes.Repeat([]byte("sustained-multi-idle-upload-chunk\n"), 150)
	if err := tw.WriteHeader(&tar.Header{
		Name: "multi.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(payload)), ModTime: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write(payload)
	_ = tw.Close()
	_ = gw.Close()
	archive := buf.Bytes()
	sum := sha256.Sum256(archive)
	archiveSHA := hex.EncodeToString(sum[:])

	chunks := 11
	chunkSz := (len(archive) + chunks - 1) / chunks
	start := time.Now()
	st, code, err := rt.StreamUpload(ctx, sandbox.UploadStreamRequest{
		SandboxID:        testSandboxID,
		ExpectedPodUID:   testPodUID,
		UploadKey:        "up-multi-idle",
		Mode:             daemonv1.UploadModeDirectory,
		Target:           "/work/workspace",
		ContentSHA256:    archiveSHA,
		ContentType:      daemonv1.ContentTypeGzip,
		UploadDeadlineAt: deadlineAt,
		MaxDuration:      15 * time.Second,
		IdleTimeout:      shortIdle,
		Body:             &trickleReader{data: archive, chunkSz: chunkSz, interval: 200 * time.Millisecond, first: true},
	})
	elapsed := time.Since(start)
	if err != nil || code != http.StatusCreated || st.Status != daemonv1.UploadStatusCommitted {
		t.Fatalf("sustained upload spanning ~5x idleTimeout failed after %v: code=%d st=%+v err=%v", elapsed, code, st, err)
	}
	if elapsed < 4*shortIdle {
		t.Fatalf("expected upload duration >= 4x idleTimeout (%v), got %v", 4*shortIdle, elapsed)
	}
	got, err := os.ReadFile(filepath.Join(layout.Workspace, "multi.txt"))
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("multi-idle uploaded content mismatch: err=%v", err)
	}

	// 2. Stalled upload pausing > shortIdle MUST fail cleanly (408 or timeout) and release slot.
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte("head"))
		time.Sleep(shortIdle + 350*time.Millisecond)
		_ = pw.Close()
	}()
	_, stallCode, stallErr := rt.StreamUpload(ctx, sandbox.UploadStreamRequest{
		SandboxID:        testSandboxID,
		ExpectedPodUID:   testPodUID,
		UploadKey:        "up-stall-fail",
		Mode:             daemonv1.UploadModeFile,
		Target:           "/work/workspace/stalled.txt",
		ContentSHA256:    archiveSHA,
		ContentType:      daemonv1.ContentTypeOctetStream,
		UploadDeadlineAt: deadlineAt,
		MaxDuration:      15 * time.Second,
		IdleTimeout:      shortIdle,
		Body:             pr,
	})
	if stallErr == nil {
		t.Fatalf("expected stalled upload > idleTimeout to fail, got code=%d", stallCode)
	}

	// 3. Early 409 UPLOAD_TARGET_EXISTS while client body is still open must return 409 promptly
	//    without hanging or racing writeLoop.
	earlyPR, earlyPW := io.Pipe()
	defer earlyPW.Close()
	_, earlyCode, earlyErr := rt.StreamUpload(ctx, sandbox.UploadStreamRequest{
		SandboxID:        testSandboxID,
		ExpectedPodUID:   testPodUID,
		UploadKey:        "up-early-409",
		Mode:             daemonv1.UploadModeDirectory,
		Target:           "/work/workspace", // already exists!
		ContentSHA256:    archiveSHA,
		ContentType:      daemonv1.ContentTypeGzip,
		UploadDeadlineAt: deadlineAt,
		MaxDuration:      15 * time.Second,
		IdleTimeout:      shortIdle,
		Body:             earlyPR,
	})
	var apiErr *sandbox.DaemonAPIError
	if !errors.As(earlyErr, &apiErr) || earlyCode != http.StatusConflict || apiErr.Body.Code != daemonv1.ErrCodeUploadTargetExists {
		t.Fatalf("expected early 409 UPLOAD_TARGET_EXISTS, got code=%d err=%v", earlyCode, earlyErr)
	}
}

func TestSandboxRuntimeFileLimitAndCancellation(t *testing.T) {
	adapter, _, layout, _ := setupLiveA4AdapterAndDaemon(t, nil)
	name := filepath.Join(layout.Outputs, "limit")
	if err := os.WriteFile(name, nil, 0600); err != nil {
		t.Fatal(err)
	}
	const limit = daemonv1.ExportMaxFileBytes
	if err := os.Truncate(name, limit+1); err != nil {
		t.Fatal(err)
	}
	open := func(ctx context.Context) (*sandbox.FileStream, error) {
		return adapter.StreamFile(ctx, testSandboxID, testPodUID, "outputs/limit", time.Minute, 10*time.Second)
	}
	var api *sandbox.DaemonAPIError
	if _, err := open(t.Context()); !errors.As(err, &api) || api.StatusCode != 413 || api.Body.Code != daemonv1.ErrCodePayloadTooLarge {
		t.Fatalf("limit+1: %v", err)
	}
	if err := os.Truncate(name, limit); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first, err := open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Body.Close()
	if _, err := open(t.Context()); !errors.As(err, &api) || api.StatusCode != 409 || api.Body.Code != daemonv1.ErrCodeBusy {
		t.Fatalf("concurrent download: %v", err)
	}
	cancel()
	first.Body.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, err := adapter.GetDaemonStatus(t.Context(), testSandboxID, testPodUID)
		if err != nil {
			t.Fatal(err)
		}
		if status.ActiveOp == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cancel did not release activity")
		}
		time.Sleep(10 * time.Millisecond)
	}
	second, err := open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Body.Close()
	h := sha256.New()
	if n, err := io.Copy(h, second.Body); err != nil || n != limit || second.Size != limit || hex.EncodeToString(h.Sum(nil)) != second.SHA256 {
		t.Fatalf("limit download: %d %v", n, err)
	}
}

func TestSandboxRuntimeExportPreflightExceedsIdleWithinTotalBudget(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	deadlineAt := now.Add(30 * time.Minute)

	sSecret, cSecret := sandboxpki.TrustSecrets(t, "agents", false, 48*time.Hour, 48*time.Hour, 48*time.Hour)
	cs := fake.NewSimpleClientset(sSecret, cSecret)
	cs.PrependReactor("create", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		sec := a.(k8stesting.CreateAction).GetObject().(*corev1.Secret)
		if sec.UID == "" {
			sec.UID = "sec-uid-exp-preflight"
		}
		return false, nil, nil
	})
	adapter, err := newSandboxAdapter(cs, cs, "agents", "ap-sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.ConfigureSandboxTLS(ctx, SandboxTLSRefs{
		ServerCASecret: sSecret.Name,
		ClientSecret:   cSecret.Name,
	}); err != nil {
		t.Fatal(err)
	}
	const cid = "0123456789abcdef0123456789abcdef"
	secRes := adapter.CreateSecret(ctx, testSandboxID, cid, deadlineAt, "")
	if secRes.Outcome != sandbox.OpSucceeded {
		t.Fatalf("create secret: %+v", secRes)
	}
	instSec, err := cs.CoreV1().Secrets("ap-sandbox").Get(ctx, secRes.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(instSec.Data[daemonv1.TLSCertFile], instSec.Data[daemonv1.TLSKeyFile])
	if err != nil {
		t.Fatal(err)
	}

	const shortIdle = 300 * time.Millisecond
	var stallAfterHeaders bool
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
			w.Header().Set(daemonv1.HeaderSandboxID, testSandboxID)
			w.Header().Set(daemonv1.HeaderPodUID, testPodUID)
			if r.URL.Path == daemonv1.PathFiles {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(daemonv1.ErrorResponse{Code: daemonv1.ErrCodeNotFound, Message: "endpoint not found"})
				return
			}
			// Simulate slow preflight > 2x shortIdle (650ms) before writing 200 headers.
			time.Sleep(650 * time.Millisecond)
			w.Header().Set("Content-Type", "multipart/mixed; boundary=ap-test-b")
			w.Header().Set(daemonv1.HeaderExportFormat, daemonv1.ExportHeaderFormatV1)
			w.Header().Set(daemonv1.HeaderSource, daemonv1.SourceSandbox)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("--ap-test-b\r\n"))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			if stallAfterHeaders {
				time.Sleep(shortIdle + 350*time.Millisecond)
			}
			_, _ = w.Write([]byte("payload\r\n--ap-test-b--\r\n"))
		}),
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{pair},
		},
	}
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsLn := tls.NewListener(rawLn, srv.TLSConfig)
	go func() { _ = srv.Serve(tlsLn) }()
	t.Cleanup(func() {
		sCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(sCtx)
	})
	adapter.daemonPortOverride = rawLn.Addr().(*net.TCPAddr).Port

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sbx-" + testSandboxID,
			Namespace: "ap-sandbox",
			UID:       types.UID(testPodUID),
			Labels:    SandboxOwnershipLabels(testSandboxID),
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "127.0.0.1"},
	}
	if _, err := cs.CoreV1().Pods("ap-sandbox").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	if _, err := adapter.StreamFile(ctx, testSandboxID, testPodUID, "outputs/a", 3*time.Second, shortIdle); !errors.Is(err, sandbox.ErrRuntimeDaemonUnreachable) {
		t.Fatalf("old daemon route should be unavailable: %v", err)
	}

	// 1. Slow preflight (650ms > 300ms idle, < 3s total budget) MUST succeed!
	stream, err := adapter.StreamExport(ctx, testSandboxID, testPodUID, []byte(`{"paths":["workspace"]}`), 3*time.Second, shortIdle)
	if err != nil {
		t.Fatalf("export with preflight > idleTimeout within total budget failed: %v", err)
	}
	got, err := io.ReadAll(stream.Body)
	_ = stream.Body.Close()
	if err != nil || !bytes.Contains(got, []byte("--ap-test-b--")) {
		t.Fatalf("expected complete export body after slow preflight, got %q err=%v", got, err)
	}

	// 2. Post-header streaming stall (> shortIdle) MUST time out!
	stallAfterHeaders = true
	stream2, err := adapter.StreamExport(ctx, testSandboxID, testPodUID, []byte(`{"paths":["workspace"]}`), 3*time.Second, shortIdle)
	if err != nil {
		t.Fatalf("expected headers before post-header stall: %v", err)
	}
	_, readErr := io.ReadAll(stream2.Body)
	_ = stream2.Body.Close()
	if readErr == nil {
		t.Fatal("expected streaming read stall after 200 headers to fail on idleTimeout")
	}
}

// TestSandboxRuntimeUploadPostEOFProcessingExceedsIdleWithinTotalBudget proves that
// once an upload body finishes streaming (EOF), waiting for the daemon's final fsync/commit
// receipt is bounded ONLY by the total upload budget, NOT shrunk to the 30s idle timeout.
func TestSandboxRuntimeUploadPostEOFProcessingExceedsIdleWithinTotalBudget(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	deadlineAt := now.Add(30 * time.Minute)

	sSecret, cSecret := sandboxpki.TrustSecrets(t, "agents", false, 48*time.Hour, 48*time.Hour, 48*time.Hour)
	cs := fake.NewSimpleClientset(sSecret, cSecret)
	cs.PrependReactor("create", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		sec := a.(k8stesting.CreateAction).GetObject().(*corev1.Secret)
		if sec.UID == "" {
			sec.UID = "sec-uid-post-eof"
		}
		return false, nil, nil
	})
	adapter, err := newSandboxAdapter(cs, cs, "agents", "ap-sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.ConfigureSandboxTLS(ctx, SandboxTLSRefs{
		ServerCASecret: sSecret.Name,
		ClientSecret:   cSecret.Name,
	}); err != nil {
		t.Fatal(err)
	}
	const cid = "fedcba9876543210fedcba9876543210"
	secRes := adapter.CreateSecret(ctx, testSandboxID, cid, deadlineAt, "")
	if secRes.Outcome != sandbox.OpSucceeded {
		t.Fatalf("create secret: %+v", secRes)
	}
	instSec, err := cs.CoreV1().Secrets("ap-sandbox").Get(ctx, secRes.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(instSec.Data[daemonv1.TLSCertFile], instSec.Data[daemonv1.TLSKeyFile])
	if err != nil {
		t.Fatal(err)
	}

	const shortIdle = 250 * time.Millisecond
	payload := []byte("post-eof-slow-fsync-payload")
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got, _ := io.ReadAll(r.Body)
			// Simulate heavy fsync/commit work AFTER body EOF that exceeds idleTimeout (650ms > 250ms)
			// while staying well inside the total upload budget (4s).
			time.Sleep(650 * time.Millisecond)
			committedAt := daemonv1.FormatTimestamp(time.Now().UTC())
			w.Header().Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
			w.Header().Set(daemonv1.HeaderSandboxID, testSandboxID)
			w.Header().Set(daemonv1.HeaderPodUID, testPodUID)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(daemonv1.UploadState{
				UploadKey:         "up-post-eof-slow",
				Mode:              daemonv1.UploadModeFile,
				Target:            "/work/workspace/post-eof.bin",
				ContentSHA256:     shaHex,
				Status:            daemonv1.UploadStatusCommitted,
				Source:            daemonv1.SourceSandbox,
				CompressedBytes:   int64(len(got)),
				UncompressedBytes: int64(len(got)),
				EntryCount:        1,
				CommittedAt:       &committedAt,
			})
		}),
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{pair},
		},
	}
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsLn := tls.NewListener(rawLn, srv.TLSConfig)
	go func() { _ = srv.Serve(tlsLn) }()
	t.Cleanup(func() {
		sCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(sCtx)
	})
	adapter.daemonPortOverride = rawLn.Addr().(*net.TCPAddr).Port

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sbx-" + testSandboxID,
			Namespace: "ap-sandbox",
			UID:       types.UID(testPodUID),
			Labels:    SandboxOwnershipLabels(testSandboxID),
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "127.0.0.1"},
	}
	if _, err := cs.CoreV1().Pods("ap-sandbox").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	receipt, code, err := adapter.StreamUpload(ctx, sandbox.UploadStreamRequest{
		SandboxID:        testSandboxID,
		ExpectedPodUID:   testPodUID,
		UploadKey:        "up-post-eof-slow",
		Mode:             daemonv1.UploadModeFile,
		Target:           "/work/workspace/post-eof.bin",
		ContentSHA256:    shaHex,
		ContentType:      daemonv1.ContentTypeOctetStream,
		UploadDeadlineAt: deadlineAt,
		MaxDuration:      4 * time.Second,
		IdleTimeout:      shortIdle,
		Body:             bytes.NewReader(payload),
	})
	if err != nil || code != http.StatusCreated || receipt.Status != daemonv1.UploadStatusCommitted {
		t.Fatalf("expected 201 committed when post-EOF commit exceeds idleTimeout within total budget, got code=%d receipt=%+v err=%v", code, receipt, err)
	}
}

type noopAbortBlockingReader struct {
	release     chan struct{}
	abortCalled atomic.Bool
}

func (r *noopAbortBlockingReader) Read([]byte) (int, error) {
	<-r.release
	return 0, io.EOF
}

func (r *noopAbortBlockingReader) AbortRead() {
	r.abortCalled.Store(true)
	// Intentionally does NOT unblock Read (simulating ResponseWriter where SetReadDeadline returns ErrNotSupported).
}

func TestGuardedUploadBodyAbortAndWaitBoundedWhenAbortReadDoesNotUnblock(t *testing.T) {
	br := &noopAbortBlockingReader{release: make(chan struct{})}
	g := newGuardedUploadBody(br)

	readEntered := make(chan struct{})
	readExited := make(chan struct{})
	go func() {
		defer close(readExited)
		close(readEntered)
		var buf [8]byte
		_, _ = g.Read(buf[:])
		_ = g.Close()
	}()
	<-readEntered
	time.Sleep(20 * time.Millisecond)

	start := time.Now()
	g.abortAndWait(func() {}, func() {})
	elapsed := time.Since(start)

	if !br.abortCalled.Load() {
		t.Fatal("expected AbortRead to be invoked")
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("abortAndWait hung instead of bounding wait at ~500ms: elapsed=%v", elapsed)
	}
	close(br.release)
	<-readExited
}
