//go:build linux

package sandboxdaemon

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

type execTestHarness struct {
	t          *testing.T
	sandboxID  string
	podUID     string
	baseURL    string
	client     *http.Client
	sm         *StateMachine
	srv        *Server
	layout     Layout
	deadlineAt time.Time
}

func newExecTestHarness(t *testing.T, execCfg *ExecConfig, idleTimeout time.Duration) *execTestHarness {
	t.Helper()
	pki := newTestPKI(t)
	sandboxID := "11111111-1111-4111-8111-111111111111"
	podUID := "22222222-2222-4222-8222-222222222222"
	tlsDir := writeInstanceTLS(t, pki, sandboxID)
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
		t.Fatal(err)
	}
	if err := os.MkdirAll(layout.Workspace, 0o750); err != nil {
		t.Fatal(err)
	}
	if idleTimeout <= 0 {
		idleTimeout = 5 * time.Minute
	}
	deadlineAt := time.Now().UTC().Add(20 * time.Minute).Truncate(time.Second)
	sm, err := NewStateMachine(StateConfig{
		SandboxID:   sandboxID,
		PodUID:      podUID,
		WorkRoot:    workRoot,
		DeadlineAt:  deadlineAt,
		IdleTimeout: idleTimeout,
	})
	if err != nil {
		t.Fatal(err)
	}
	if execCfg == nil {
		execCfg = &ExecConfig{}
	}
	if execCfg.BaseHome == "" {
		execCfg.BaseHome = t.TempDir()
	}
	if execCfg.BaseTmpDir == "" {
		execCfg.BaseTmpDir = t.TempDir()
	}
	srv, err := NewServer(ServerConfig{
		ListenAddr: "127.0.0.1:0",
		TLSDir:     tlsDir,
		State:      sm,
		Layout:     layout,
		Exec:       execCfg,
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
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.HTTPServer().Shutdown(ctx)
		_ = sm.WaitActiveDone(ctx)
	})
	return &execTestHarness{
		t:          t,
		sandboxID:  sandboxID,
		podUID:     podUID,
		baseURL:    "https://" + rawLn.Addr().String(),
		client:     newTestClient(t, pki, sandboxID, pki.cpClientCert),
		sm:         sm,
		srv:        srv,
		layout:     layout,
		deadlineAt: deadlineAt,
	}
}

func (h *execTestHarness) doReq(ctx context.Context, method, path string, body any) (*http.Response, []byte) {
	h.t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatal(err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, h.baseURL+path, rdr)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
	req.Header.Set(daemonv1.HeaderSandboxID, h.sandboxID)
	req.Header.Set(daemonv1.HeaderPodUID, h.podUID)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s failed: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp, data
}

func (h *execTestHarness) postExec(req daemonv1.ExecRequest) (int, daemonv1.ExecState, daemonv1.ErrorResponse) {
	h.t.Helper()
	if req.Cwd == "" {
		req.Cwd = "/work/workspace"
	}
	if req.RequestFingerprint == "" {
		req.RequestFingerprint = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	}
	if req.EffectiveDeadlineAt == "" {
		req.EffectiveDeadlineAt = daemonv1.FormatTimestamp(h.deadlineAt)
	}
	resp, data := h.doReq(context.Background(), http.MethodPost, daemonv1.PathExecs, req)
	var st daemonv1.ExecState
	var errResp daemonv1.ErrorResponse
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := json.Unmarshal(data, &st); err != nil {
			h.t.Fatalf("decode ExecState: %v body=%s", err, data)
		}
	} else {
		_ = json.Unmarshal(data, &errResp)
	}
	return resp.StatusCode, st, errResp
}

func (h *execTestHarness) waitExec(execID string, waitMs int) daemonv1.ExecState {
	h.t.Helper()
	path := daemonv1.ExecPath(execID)
	if waitMs > 0 {
		path += "?waitMs=" + strconv.Itoa(waitMs)
	}
	resp, data := h.doReq(context.Background(), http.MethodGet, path, nil)
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("GET %s = %d body=%s", path, resp.StatusCode, data)
	}
	var st daemonv1.ExecState
	if err := json.Unmarshal(data, &st); err != nil {
		h.t.Fatalf("decode GET ExecState: %v", err)
	}
	return st
}

func (h *execTestHarness) readAllLogs(execID, stream string, chunkSize int64) (content []byte, truncated bool, emitted int64, total int64) {
	h.t.Helper()
	var offset int64
	for {
		path := fmt.Sprintf("%s?stream=%s&offset=%d&maxBytes=%d", daemonv1.ExecLogsPath(execID), stream, offset, chunkSize)
		resp, data := h.doReq(context.Background(), http.MethodGet, path, nil)
		if resp.StatusCode != http.StatusOK {
			h.t.Fatalf("GET %s = %d body=%s", path, resp.StatusCode, data)
		}
		sum := sha256.Sum256(data)
		if got := resp.Header.Get(daemonv1.HeaderSliceSHA256); got != hex.EncodeToString(sum[:]) {
			h.t.Fatalf("slice digest mismatch: header=%s actual=%x", got, sum)
		}
		if resp.Header.Get(daemonv1.HeaderSource) != daemonv1.SourceSandbox {
			h.t.Fatalf("missing source=sandbox header")
		}
		content = append(content, data...)
		nextOff, _ := strconv.ParseInt(resp.Header.Get(daemonv1.HeaderNextOffset), 10, 64)
		total, _ = strconv.ParseInt(resp.Header.Get(daemonv1.HeaderTotalBytes), 10, 64)
		emitted, _ = strconv.ParseInt(resp.Header.Get(daemonv1.HeaderEmittedBytes), 10, 64)
		truncated, _ = strconv.ParseBool(resp.Header.Get(daemonv1.HeaderTruncated))
		eof, _ := strconv.ParseBool(resp.Header.Get(daemonv1.HeaderEOF))
		if nextOff != offset+int64(len(data)) {
			h.t.Fatalf("nextOffset=%d want %d", nextOff, offset+int64(len(data)))
		}
		offset = nextOff
		if eof {
			return content, truncated, emitted, total
		}
	}
}

// Group 1 & Group 7: Two rounds sharing files on same UID, instant exit, spawn fail,
// large unconsumed stdin (EPIPE), early pipe close, dual-stream & global log truncation,
// pagination/resume/416, and symlink/FIFO log defense.
func TestDaemonExecLinuxGroup1And7(t *testing.T) {
	h := newExecTestHarness(t, &ExecConfig{
		LogStreamMaxBytes: 4096,
		LogTotalMaxBytes:  20000,
	}, 5*time.Minute)

	// Round 1 writes a file into /work/workspace; Round 2 reads it.
	const id1 = "33333333-3333-4333-8333-333333333301"
	code, _, errResp := h.postExec(daemonv1.ExecRequest{
		ExecID: id1, OpKey: "r1",
		Argv: []string{"sh", "-c", "printf 'round1-payload' > shared.txt && echo r1-ok"},
	})
	if code != http.StatusAccepted {
		t.Fatalf("round 1 submit = %d err=%+v", code, errResp)
	}
	st1 := h.waitExec(id1, 5000)
	if st1.Status != daemonv1.ExecStatusSucceeded || st1.ExitCode == nil || *st1.ExitCode != 0 || st1.ReapClean == nil || !*st1.ReapClean {
		t.Fatalf("round 1 unexpected state: %+v", st1)
	}

	const id2 = "33333333-3333-4333-8333-333333333302"
	code, _, errResp = h.postExec(daemonv1.ExecRequest{
		ExecID: id2, OpKey: "r2",
		Argv: []string{"sh", "-c", "cat shared.txt && echo -n ':r2-ok'"},
	})
	if code != http.StatusAccepted {
		t.Fatalf("round 2 submit = %d err=%+v", code, errResp)
	}
	st2 := h.waitExec(id2, 5000)
	if st2.Status != daemonv1.ExecStatusSucceeded {
		t.Fatalf("round 2 failed: %+v", st2)
	}
	out2, trunc2, _, _ := h.readAllLogs(id2, daemonv1.LogStreamStdout, 5)
	if string(out2) != "round1-payload:r2-ok" || trunc2 {
		t.Fatalf("round 2 stdout = %q trunc=%v", string(out2), trunc2)
	}
	// Offset out of range -> 416 LOG_OFFSET_OUT_OF_RANGE.
	resp416, _ := h.doReq(context.Background(), http.MethodGet, daemonv1.ExecLogsPath(id2)+"?stream=stdout&offset=9999", nil)
	if resp416.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("expected 416 for offset > totalBytes, got %d", resp416.StatusCode)
	}

	// Instant non-zero exit.
	const id3 = "33333333-3333-4333-8333-333333333303"
	code, _, _ = h.postExec(daemonv1.ExecRequest{ExecID: id3, OpKey: "r3", Argv: []string{"sh", "-c", "exit 7"}})
	if code != http.StatusAccepted {
		t.Fatalf("exit 7 submit = %d", code)
	}
	st3 := h.waitExec(id3, 5000)
	if st3.Status != daemonv1.ExecStatusFailed || st3.ExitCode == nil || *st3.ExitCode != 7 || st3.ErrorCode != nil {
		t.Fatalf("unexpected exit 7 state: %+v", st3)
	}

	// Spawn failure -> 202 with failed handle & EXEC_SPAWN_FAILED.
	const id4 = "33333333-3333-4333-8333-333333333304"
	code, st4, _ := h.postExec(daemonv1.ExecRequest{ExecID: id4, OpKey: "r4", Argv: []string{"/no/such/binary/xyz"}})
	if code != http.StatusAccepted || st4.Status != daemonv1.ExecStatusFailed || st4.ErrorCode == nil || *st4.ErrorCode != daemonv1.ErrCodeExecSpawnFailed || st4.StartedAt != nil || st4.ReapClean == nil || !*st4.ReapClean {
		t.Fatalf("unexpected spawn failure state: code=%d st=%+v", code, st4)
	}

	// 1 MiB unconsumed stdin (early exit / EPIPE) returns 202 immediately and finishes succeeded.
	const id5 = "33333333-3333-4333-8333-333333333305"
	bigStdin := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("S"), 1<<20))
	code, _, _ = h.postExec(daemonv1.ExecRequest{
		ExecID: id5, OpKey: "r5",
		Argv:        []string{"sh", "-c", "exec 0<&- 1>&- 2>&-; exit 0"},
		StdinBase64: bigStdin,
	})
	if code != http.StatusAccepted {
		t.Fatalf("1 MiB unconsumed stdin submit = %d", code)
	}
	st5 := h.waitExec(id5, 5000)
	if st5.Status != daemonv1.ExecStatusSucceeded || st5.ReapClean == nil || !*st5.ReapClean {
		t.Fatalf("1 MiB unconsumed stdin failed: %+v", st5)
	}

	// Dual-stream exact boundary & +1 byte truncation (per-stream and global):
	// Exact 4096 bytes -> truncated=false; 4097 bytes (even aligned) -> truncated=true!
	const idExact = "33333333-3333-4333-8333-333333333310"
	code, _, _ = h.postExec(daemonv1.ExecRequest{
		ExecID: idExact, OpKey: "r-exact",
		Argv: []string{"sh", "-c", "head -c 4096 /dev/zero | tr '\\0' 'X'"},
	})
	if code != http.StatusAccepted {
		t.Fatalf("exact boundary submit = %d", code)
	}
	stExact := h.waitExec(idExact, 5000)
	if stExact.Status != daemonv1.ExecStatusSucceeded || stExact.StdoutTruncated || stExact.StdoutRetainedBytes != 4096 || stExact.StdoutBytes != 4096 {
		t.Fatalf("exact 4096 bytes must NOT set truncated=true: %+v", stExact)
	}
	_, truncEx, emitEx, totEx := h.readAllLogs(idExact, daemonv1.LogStreamStdout, 4096)
	if truncEx || emitEx != 4096 || totEx != 4096 {
		t.Fatalf("exact 4096 log headers mismatch: trunc=%v emit=%d tot=%d", truncEx, emitEx, totEx)
	}

	// Dual-stream aligned overflow (chunk-aligned 4096 + 1 byte -> truncated=true on both streams).
	const id6 = "33333333-3333-4333-8333-333333333306"
	code, _, _ = h.postExec(daemonv1.ExecRequest{
		ExecID: id6, OpKey: "r6",
		Argv: []string{"sh", "-c", "(head -c 4097 /dev/zero | tr '\\0' 'O') & (head -c 4097 /dev/zero | tr '\\0' 'E' >&2) & wait"},
	})
	if code != http.StatusAccepted {
		t.Fatalf("dual truncation submit = %d", code)
	}
	st6 := h.waitExec(id6, 5000)
	if st6.Status != daemonv1.ExecStatusSucceeded ||
		!st6.StdoutTruncated || st6.StdoutRetainedBytes != 4096 || st6.StdoutBytes != 4097 ||
		!st6.StderrTruncated || st6.StderrRetainedBytes != 4096 || st6.StderrBytes != 4097 {
		t.Fatalf("expected truncated=true on both 4097-byte streams: %+v", st6)
	}
	out6, trunc6, emit6, tot6 := h.readAllLogs(id6, daemonv1.LogStreamStdout, 1024)
	if len(out6) != 4096 || !trunc6 || emit6 != 4097 || tot6 != 4096 {
		t.Fatalf("stdout slice mismatch: len=%d trunc=%v emit=%d tot=%d", len(out6), trunc6, emit6, tot6)
	}

	// Next exec hits remaining global log budget (10000 total; 4096+4096+4096 already used -> 0 left? Wait: test global exact & +1 in separate harness below!).
	// Internal batch snapshot GET /v1/execs returns all recorded execs without resetting idleSince.
	respList, rawList := h.doReq(context.Background(), http.MethodGet, daemonv1.PathExecs, nil)
	if respList.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/execs = %d body=%s", respList.StatusCode, rawList)
	}
	var listResp daemonv1.ExecListResponse
	if err := json.Unmarshal(rawList, &listResp); err != nil || len(listResp.Items) < 6 {
		t.Fatalf("GET /v1/execs decoded %d items err=%v", len(listResp.Items), err)
	}

	// Tampering defense: replacing a log file with a FIFO must NOT block GET /logs.
	logPath := filepath.Join(h.layout.StateDir, "execs", id2, "stdout.log")
	_ = os.Remove(logPath)
	if err := syscall.Mkfifo(logPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	ctxTO, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	respFIFO, _ := h.doReq(ctxTO, http.MethodGet, daemonv1.ExecLogsPath(id2)+"?stream=stdout&offset=0", nil)
	if respFIFO.StatusCode == http.StatusOK {
		t.Fatalf("expected FIFO tampered log file to be rejected, got 200")
	}
}

// Regression test matching exact parent repro:
// `head -c 18000000 /dev/zero & head -c 18000000 /dev/zero >&2; wait` under real 16 MiB per-stream cap,
// plus global budget exact vs +1 boundary and dynamic snapshot invariant (emitted >= retained).
func TestDaemonExecLinuxReal16MiBAlignedTruncationAndGlobalBudget(t *testing.T) {
	// 1. Real default 16 MiB per-stream cap with exact 18,000,000 bytes on both stdout & stderr.
	h := newExecTestHarness(t, nil, 5*time.Minute)
	const idBig = "33333333-3333-4333-8333-333333333391"
	code, _, errResp := h.postExec(daemonv1.ExecRequest{
		ExecID: idBig, OpKey: "real-18mb-dual",
		Argv: []string{"sh", "-c", "head -c 18000000 /dev/zero & head -c 18000000 /dev/zero >&2; wait"},
	})
	if code != http.StatusAccepted {
		t.Fatalf("18MB dual submit = %d %+v", code, errResp)
	}
	// Poll dynamically while running to assert emitted >= retained invariant.
	for {
		st := h.waitExec(idBig, 50)
		if st.StdoutBytes < st.StdoutRetainedBytes || st.StderrBytes < st.StderrRetainedBytes {
			t.Fatalf("dynamic snapshot violated emitted >= retained: %+v", st)
		}
		if daemonv1.IsTerminalDaemonExecStatus(st.Status) {
			if st.Status != daemonv1.ExecStatusSucceeded ||
				!st.StdoutTruncated || st.StdoutRetainedBytes != daemonv1.LogStreamRetainedMaxBytes || st.StdoutBytes != 18000000 ||
				!st.StderrTruncated || st.StderrRetainedBytes != daemonv1.LogStreamRetainedMaxBytes || st.StderrBytes != 18000000 {
				t.Fatalf("18MB dual-stream truncation bug: %+v", st)
			}
			break
		}
	}
	// Verify log headers agree with ExecState on both streams.
	for _, streamName := range []string{daemonv1.LogStreamStdout, daemonv1.LogStreamStderr} {
		resp, _ := h.doReq(context.Background(), http.MethodGet, daemonv1.ExecLogsPath(idBig)+"?stream="+streamName+"&offset=0&maxBytes=16", nil)
		if resp.StatusCode != http.StatusOK ||
			resp.Header.Get(daemonv1.HeaderTruncated) != "true" ||
			resp.Header.Get(daemonv1.HeaderTotalBytes) != strconv.FormatInt(daemonv1.LogStreamRetainedMaxBytes, 10) ||
			resp.Header.Get(daemonv1.HeaderEmittedBytes) != "18000000" {
			t.Fatalf("log headers disagree for %s: status=%d headers=%v", streamName, resp.StatusCode, resp.Header)
		}
	}

	// 2. Global budget exact alignment (no truncation) vs +1 byte (truncation).
	hg := newExecTestHarness(t, &ExecConfig{
		LogStreamMaxBytes: 8192,
		LogTotalMaxBytes:  6000,
	}, 5*time.Minute)
	const idG1 = "33333333-3333-4333-8333-333333333392"
	_, _, _ = hg.postExec(daemonv1.ExecRequest{ExecID: idG1, OpKey: "g1", Argv: []string{"sh", "-c", "head -c 6000 /dev/zero | tr '\\0' 'A'"}})
	stG1 := hg.waitExec(idG1, 5000)
	if stG1.StdoutTruncated || stG1.StdoutRetainedBytes != 6000 || stG1.StdoutBytes != 6000 {
		t.Fatalf("exact global budget match must NOT truncate: %+v", stG1)
	}
	const idG2 = "33333333-3333-4333-8333-333333333393"
	_, _, _ = hg.postExec(daemonv1.ExecRequest{ExecID: idG2, OpKey: "g2", Argv: []string{"sh", "-c", "printf 'Z'"}})
	stG2 := hg.waitExec(idG2, 5000)
	if !stG2.StdoutTruncated || stG2.StdoutRetainedBytes != 0 || stG2.StdoutBytes != 1 {
		t.Fatalf("+1 byte past global budget must truncate with 0 retained: %+v", stG2)
	}

	// More than a pipe buffer on both streams must drain even with no retention left.
	const idTail = "33333333-3333-4333-8333-333333333394"
	tailCode, _, tailErr := hg.postExec(daemonv1.ExecRequest{ExecID: idTail, OpKey: "tail", Argv: []string{"sh", "-ec",
		"head -c 1048576 /dev/zero; head -c 1048576 /dev/zero >&2; printf final > ../outputs/tail.txt"}})
	if tailCode != http.StatusAccepted {
		t.Fatalf("tail exec: %d %v", tailCode, tailErr)
	}
	st := hg.waitExec(idTail, 5000)
	if st.Status != daemonv1.ExecStatusSucceeded || st.StdoutBytes != 1048576 || st.StderrBytes != 1048576 ||
		st.StdoutRetainedBytes != 0 || st.StderrRetainedBytes != 0 || !st.StdoutTruncated || !st.StderrTruncated {
		t.Fatalf("failed to drain after exhaustion: %+v", st)
	}
	resp, body := hg.doReq(t.Context(), http.MethodPost, daemonv1.PathExports, daemonv1.ExportRequest{Paths: []string{"outputs/tail.txt"}, Format: "tar+gzip"})
	archive, manifest := verifyExportParts(t, resp, body)
	if len(manifest.Entries) != 1 || manifest.Entries[0].Path != "outputs/tail.txt" || manifest.Entries[0].SHA256 == nil || *manifest.Entries[0].SHA256 != sha256Hex([]byte("final")) {
		t.Fatalf("missing final output: %+v", manifest)
	}
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	hdr, err := tr.Next()
	if err != nil || hdr.Name != "outputs/tail.txt" {
		t.Fatalf("answer entry: %v, %v", hdr, err)
	}
	if data, err := io.ReadAll(tr); err != nil || string(data) != "final" {
		t.Fatalf("answer: %q, %v", data, err)
	}
}

// Group 3: Busy mutex (does not consume key), cwd missing, fence-absent, long-poll
// disconnect does NOT kill child, sub-second command timeout, state-machine cancel
// before/during spawn (no production test hooks), repeated kill, and reap failure ->
// failed (never succeeded) + unhealthy blocking next exec.
func TestDaemonExecLinuxGroup3LifecycleSignalsAndReapFailure(t *testing.T) {
	h := newExecTestHarness(t, &ExecConfig{
		ReapTimeout: 400 * time.Millisecond,
	}, 5*time.Minute)

	// 1. EXEC_CWD_MISSING -> 422 + not_started.
	const idMissingCwd = "33333333-3333-4333-8333-333333333401"
	code, _, errResp := h.postExec(daemonv1.ExecRequest{
		ExecID: idMissingCwd, OpKey: "cwd-miss", Cwd: "/work/workspace/does-not-exist",
		Argv: []string{"true"},
	})
	if code != http.StatusUnprocessableEntity || errResp.Code != daemonv1.ErrCodeExecCwdMissing {
		t.Fatalf("expected 422 EXEC_CWD_MISSING, got %d %+v", code, errResp)
	}
	stMiss := h.waitExec(idMissingCwd, 0)
	if stMiss.Status != daemonv1.ExecStatusNotStarted {
		t.Fatalf("expected not_started for missing cwd, got %+v", stMiss)
	}
	if err := os.Symlink("../.staging", filepath.Join(h.layout.Workspace, "hidden")); err != nil {
		t.Fatal(err)
	}
	code, _, errResp = h.postExec(daemonv1.ExecRequest{
		ExecID: "33333333-3333-4333-8333-333333333499", OpKey: "cwd-stage", Cwd: "/work/workspace/hidden", Argv: []string{"true"},
	})
	if code != http.StatusUnprocessableEntity || errResp.Code != daemonv1.ErrCodeExecCwdMissing {
		t.Fatalf("staging alias: %d %+v", code, errResp)
	}

	// 2. fence-absent on unknown ID -> {existed:false, fenced:true}, late POST -> 409 EXEC_FENCED.
	const idFenced = "33333333-3333-4333-8333-333333333402"
	respFA, rawFA := h.doReq(context.Background(), http.MethodPost, daemonv1.ExecFenceAbsentPath(idFenced), struct{}{})
	var fa daemonv1.ExecFenceAbsentResponse
	_ = json.Unmarshal(rawFA, &fa)
	if respFA.StatusCode != http.StatusOK || fa.Existed || !fa.Fenced {
		t.Fatalf("unexpected fence-absent: %d %+v", respFA.StatusCode, fa)
	}
	code, _, errResp = h.postExec(daemonv1.ExecRequest{ExecID: idFenced, OpKey: "fenced", Argv: []string{"true"}})
	if code != http.StatusConflict || errResp.Code != daemonv1.ErrCodeExecFenced {
		t.Fatalf("expected 409 EXEC_FENCED, got %d %+v", code, errResp)
	}

	// 3. Cancel BEFORE spawn linearization via real StateMachine transitions (zero production hooks).
	const idCancelBefore = "33333333-3333-4333-8333-333333333403"
	sessBefore, _, errB, _ := h.sm.BeginExec(ExecBeginParams{
		ExecID: idCancelBefore, OpKey: "cancel-before",
		RequestFingerprint: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		EffectiveDeadline:  h.deadlineAt,
	})
	if errB != nil || sessBefore == nil {
		t.Fatalf("BeginExec cancel-before failed: %+v", errB)
	}
	if stObs := h.waitExec(idCancelBefore, 0); stObs.Status != daemonv1.ExecStatusStarting {
		t.Fatalf("expected starting before spawn, got %+v", stObs)
	}
	respK, _ := h.doReq(context.Background(), http.MethodPost, daemonv1.ExecKillPath(idCancelBefore), map[string]int{"gracePeriodSeconds": 1})
	if respK.StatusCode != http.StatusAccepted {
		t.Fatalf("kill before spawn = %d, want 202", respK.StatusCode)
	}
	proceed, stCB := sessBefore.LinearizeSpawn()
	if proceed || stCB.Status != daemonv1.ExecStatusCancelled || stCB.TerminatedBy == nil || *stCB.TerminatedBy != daemonv1.TerminatedByCallerKill || stCB.StartedAt != nil {
		t.Fatalf("expected LinearizeSpawn abort before execve: proceed=%v st=%+v", proceed, stCB)
	}

	// 4. Cancel DURING spawn (pendingCancel handoff) via real StateMachine transitions.
	const idCancelDuring = "33333333-3333-4333-8333-333333333404"
	sessDuring, _, errD, _ := h.sm.BeginExec(ExecBeginParams{
		ExecID: idCancelDuring, OpKey: "cancel-during",
		RequestFingerprint: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		EffectiveDeadline:  h.deadlineAt,
	})
	if errD != nil || sessDuring == nil {
		t.Fatalf("BeginExec cancel-during failed: %+v", errD)
	}
	if ok, _ := sessDuring.LinearizeSpawn(); !ok {
		t.Fatal("expected LinearizeSpawn to enter spawning=true")
	}
	respKD, _ := h.doReq(context.Background(), http.MethodPost, daemonv1.ExecKillPath(idCancelDuring), map[string]int{"gracePeriodSeconds": 0})
	if respKD.StatusCode != http.StatusAccepted {
		t.Fatalf("kill during spawn = %d, want 202", respKD.StatusCode)
	}
	// Repeated kill while spawning must NOT overwrite grace=0.
	respKD2, _ := h.doReq(context.Background(), http.MethodPost, daemonv1.ExecKillPath(idCancelDuring), map[string]int{"gracePeriodSeconds": 9})
	if respKD2.StatusCode != http.StatusAccepted {
		t.Fatalf("second kill during spawn = %d, want 202", respKD2.StatusCode)
	}
	_, immediateCancel := sessDuring.CompleteSpawn(42424)
	if immediateCancel == nil || immediateCancel.terminatedBy != daemonv1.TerminatedByCallerKill || immediateCancel.grace != 0 {
		t.Fatalf("expected immediateCancel handoff with first grace=0, got %+v", immediateCancel)
	}
	sessDuring.Finish(ExecOutcome{Status: daemonv1.ExecStatusCancelled, TerminatedBy: immediateCancel.terminatedBy, ReapClean: true})

	// 5. Busy mutex (does NOT consume key) + long-poll disconnect does NOT kill child.
	const idRun = "33333333-3333-4333-8333-333333333405"
	const idBusy = "33333333-3333-4333-8333-333333333406"
	code, _, _ = h.postExec(daemonv1.ExecRequest{
		ExecID: idRun, OpKey: "run-wait",
		Argv: []string{"sh", "-c", "sleep 0.5 && echo still-alive"},
	})
	if code != http.StatusAccepted {
		t.Fatalf("run-wait submit = %d", code)
	}
	// Concurrent exec gets 409 BUSY and does NOT consume idBusy.
	codeBusy, _, errBusy := h.postExec(daemonv1.ExecRequest{ExecID: idBusy, OpKey: "busy-retry", Argv: []string{"echo", "after-busy"}})
	if codeBusy != http.StatusConflict || errBusy.Code != daemonv1.ErrCodeBusy {
		t.Fatalf("expected 409 BUSY, got %d %+v", codeBusy, errBusy)
	}
	// Disconnect long-poll GET after 100ms; child MUST keep running and succeed.
	discCtx, discCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	reqLP, _ := http.NewRequestWithContext(discCtx, http.MethodGet, h.baseURL+daemonv1.ExecPath(idRun)+"?waitMs=10000", nil)
	reqLP.Header.Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
	reqLP.Header.Set(daemonv1.HeaderSandboxID, h.sandboxID)
	reqLP.Header.Set(daemonv1.HeaderPodUID, h.podUID)
	_, _ = h.client.Do(reqLP)
	discCancel()

	stRun := h.waitExec(idRun, 5000)
	if stRun.Status != daemonv1.ExecStatusSucceeded {
		t.Fatalf("long-poll disconnect must not kill child; got %+v", stRun)
	}
	// Retry idBusy with the exact same ID now succeeds!
	codeRetry, _, errRetry := h.postExec(daemonv1.ExecRequest{ExecID: idBusy, OpKey: "busy-retry", Argv: []string{"echo", "after-busy"}})
	if codeRetry != http.StatusAccepted {
		t.Fatalf("retrying idBusy after slot freed failed: %d %+v", codeRetry, errRetry)
	}
	if stBusy := h.waitExec(idBusy, 5000); stBusy.Status != daemonv1.ExecStatusSucceeded {
		t.Fatalf("retried idBusy state = %+v", stBusy)
	}

	// 6. Command timeout (RFC3339Nano full 1s, not truncated to ms!) + post-terminal kill preserves timed_out.
	const idTO = "33333333-3333-4333-8333-333333333407"
	startTO := time.Now()
	code, _, _ = h.postExec(daemonv1.ExecRequest{
		ExecID: idTO, OpKey: "cmd-timeout",
		Argv:                []string{"sh", "-c", "sleep 10"},
		EffectiveDeadlineAt: daemonv1.FormatTimestampNano(time.Now().UTC().Add(1 * time.Second)),
	})
	if code != http.StatusAccepted {
		t.Fatalf("timeout exec submit = %d", code)
	}
	stTO := h.waitExec(idTO, 6000)
	elapsedTO := time.Since(startTO)
	if stTO.Status != daemonv1.ExecStatusTimedOut || !stTO.TimedOut || stTO.TerminatedBy == nil || *stTO.TerminatedBy != daemonv1.TerminatedByExecTimeout {
		t.Fatalf("expected timed_out(exec_timeout), got %+v", stTO)
	}
	if elapsedTO < 800*time.Millisecond {
		t.Fatalf("RFC3339Nano 1s timeout fired prematurely in %v", elapsedTO)
	}
	respKAfter, rawKAfter := h.doReq(context.Background(), http.MethodPost, daemonv1.ExecKillPath(idTO), map[string]int{"gracePeriodSeconds": 0})
	var stKAfter daemonv1.ExecState
	_ = json.Unmarshal(rawKAfter, &stKAfter)
	if respKAfter.StatusCode != http.StatusOK || stKAfter.Status != daemonv1.ExecStatusTimedOut {
		t.Fatalf("post-terminal kill must return 200 preserving timed_out: %d %+v", respKAfter.StatusCode, stKAfter)
	}

	// 7. Reap failure (non-PID-1 detached grandchild holds stdout open past 400ms ReapTimeout):
	// MUST set status=failed (NEVER succeeded!), reapClean=false, errorCode=REAP_FAILED,
	// lifecycle=unhealthy, block next exec, while keeping facts & logs readable.
	if os.Getpid() != 1 {
		const idLeak = "33333333-3333-4333-8333-333333333408"
		code, _, _ = h.postExec(daemonv1.ExecRequest{
			ExecID: idLeak, OpKey: "reap-fail",
			Argv: []string{"sh", "-c", "echo before-leak; setsid sh -c 'sleep 1.2' & sleep 0.1; exit 0"},
		})
		if code != http.StatusAccepted {
			t.Fatalf("reap-fail submit = %d", code)
		}
		stLeak := h.waitExec(idLeak, 5000)
		if stLeak.Status != daemonv1.ExecStatusFailed || stLeak.ReapClean == nil || *stLeak.ReapClean || stLeak.ErrorCode == nil || *stLeak.ErrorCode != daemonv1.ErrCodeReapFailed {
			t.Fatalf("expected status=failed reapClean=false REAP_FAILED, got %+v", stLeak)
		}
		status := h.sm.Status()
		if status.Lifecycle != daemonv1.LifecycleUnhealthy {
			t.Fatalf("expected daemon unhealthy after reap failure, got %+v", status)
		}
		// Next exec MUST be rejected with 500 DAEMON_UNHEALTHY.
		const idAfterUnhealthy = "33333333-3333-4333-8333-333333333409"
		codeNext, _, errNext := h.postExec(daemonv1.ExecRequest{ExecID: idAfterUnhealthy, OpKey: "blocked", Argv: []string{"true"}})
		if codeNext != http.StatusInternalServerError || errNext.Code != daemonv1.ErrCodeDaemonUnhealthy {
			t.Fatalf("expected 500 DAEMON_UNHEALTHY after reap fail, got %d %+v", codeNext, errNext)
		}
		// Existing logs remain readable.
		outLeak, _, _, _ := h.readAllLogs(idLeak, daemonv1.LogStreamStdout, 1024)
		if !strings.Contains(string(outLeak), "before-leak") {
			t.Fatalf("expected readable logs after reap failure, got %q", string(outLeak))
		}
	}
}

// Group 5 (daemon env): base -> frozen TemplateEnv -> request env; PATH resolution;
// no ambient daemon/control env leakage.
func TestDaemonExecLinuxGroup5EnvironmentWhitelistAndPathLookup(t *testing.T) {
	t.Setenv("AMBIENT_SECRET_SHOULD_NOT_LEAK", "top-secret-host-val")
	t.Setenv(daemonv1.EnvSandboxID, "should-not-leak-control")

	toolDir := t.TempDir()
	toolPath := filepath.Join(toolDir, "my-custom-tool")
	if err := os.WriteFile(toolPath, []byte("#!/bin/sh\necho custom-tool-ran\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	h := newExecTestHarness(t, &ExecConfig{
		TemplateEnv: map[string]string{
			"TPL_ONLY":     "from-template",
			"TPL_OVERRIDE": "template-val",
		},
	}, 5*time.Minute)

	const idEnv = "33333333-3333-4333-8333-333333333501"
	code, _, errResp := h.postExec(daemonv1.ExecRequest{
		ExecID: idEnv, OpKey: "env-check",
		Argv: []string{"sh", "-c", "env"},
		Env: map[string]string{
			"TPL_OVERRIDE": "request-wins",
			"REQ_ONLY":     "from-request",
		},
	})
	if code != http.StatusAccepted {
		t.Fatalf("env-check submit = %d %+v", code, errResp)
	}
	st := h.waitExec(idEnv, 5000)
	if st.Status != daemonv1.ExecStatusSucceeded {
		t.Fatalf("env-check failed: %+v", st)
	}
	rawEnv, _, _, _ := h.readAllLogs(idEnv, daemonv1.LogStreamStdout, 4096)
	envStr := string(rawEnv)
	for _, want := range []string{"TPL_ONLY=from-template", "TPL_OVERRIDE=request-wins", "REQ_ONLY=from-request", "LANG=C.UTF-8"} {
		if !strings.Contains(envStr, want) {
			t.Fatalf("expected %q in child env:\n%s", want, envStr)
		}
	}
	for _, forbid := range []string{"AMBIENT_SECRET_SHOULD_NOT_LEAK", daemonv1.EnvSandboxID} {
		if strings.Contains(envStr, forbid) {
			t.Fatalf("leaked forbidden var %q into child env:\n%s", forbid, envStr)
		}
	}

	// Executable resolution uses final merged PATH (request PATH overrides base PATH).
	const idPath = "33333333-3333-4333-8333-333333333502"
	code, _, errResp = h.postExec(daemonv1.ExecRequest{
		ExecID: idPath, OpKey: "path-lookup",
		Argv: []string{"my-custom-tool"},
		Env:  map[string]string{"PATH": toolDir + ":/usr/bin:/bin"},
	})
	if code != http.StatusAccepted {
		t.Fatalf("path-lookup submit = %d %+v", code, errResp)
	}
	stPath := h.waitExec(idPath, 5000)
	if stPath.Status != daemonv1.ExecStatusSucceeded {
		t.Fatalf("path-lookup failed: %+v", stPath)
	}
	outPath, _, _, _ := h.readAllLogs(idPath, daemonv1.LogStreamStdout, 1024)
	if strings.TrimSpace(string(outPath)) != "custom-tool-ran" {
		t.Fatalf("unexpected custom tool output: %q", string(outPath))
	}

	// Default PATH appends /work/bin:/work/tools/bin after system directories (system commands win).
	const wantDefaultPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/work/bin:/work/tools/bin"
	if daemonv1.DefaultBasePath != wantDefaultPath || (&execRunner{layout: Layout{WorkRoot: daemonv1.MountWorkRoot}}).defaultPath() != wantDefaultPath {
		t.Fatalf("unexpected DefaultBasePath=%q", daemonv1.DefaultBasePath)
	}
	if err := os.WriteFile(filepath.Join(h.layout.WorkRoot, "bin", "tool-in-bin"), []byte("#!/bin/sh\necho from-work-bin\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(h.layout.WorkRoot, "tools", "bin"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.layout.WorkRoot, "tools", "bin", "tool-in-tools-bin"), []byte("#!/bin/sh\necho from-work-tools-bin\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.layout.WorkRoot, "bin", "true"), []byte("#!/bin/sh\necho shadowed\nexit 9\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		cmd, wantOut string
	}{
		{"tool-in-bin", "from-work-bin"},
		{"tool-in-tools-bin", "from-work-tools-bin"},
		{"true", ""},
	} {
		execID := fmt.Sprintf("33333333-3333-4333-8333-33333333351%d", i)
		c, _, er := h.postExec(daemonv1.ExecRequest{ExecID: execID, OpKey: "default-path-" + tc.cmd, Argv: []string{tc.cmd}})
		if c != http.StatusAccepted {
			t.Fatalf("%s submit = %d %+v", tc.cmd, c, er)
		}
		res := h.waitExec(execID, 5000)
		if res.Status != daemonv1.ExecStatusSucceeded {
			t.Fatalf("%s failed (system precedence or tool dir broken): %+v", tc.cmd, res)
		}
		got, _, _, _ := h.readAllLogs(execID, daemonv1.LogStreamStdout, 1024)
		if strings.TrimSpace(string(got)) != tc.wantOut {
			t.Fatalf("%s stdout = %q, want %q", tc.cmd, string(got), tc.wantOut)
		}
	}

	// Template explicit PATH overrides default PATH, and per-exec PATH overrides template PATH.
	tplToolDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tplToolDir, "tpl-go"), []byte("#!/bin/sh\necho from-tpl-path\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	hTpl := newExecTestHarness(t, &ExecConfig{
		TemplateEnv: map[string]string{"PATH": daemonv1.DefaultSystemPath + ":" + tplToolDir},
	}, 5*time.Minute)
	const idTplPath = "33333333-3333-4333-8333-333333333520"
	if c, _, er := hTpl.postExec(daemonv1.ExecRequest{ExecID: idTplPath, OpKey: "tpl-path", Argv: []string{"tpl-go"}}); c != http.StatusAccepted {
		t.Fatalf("tpl-path submit = %d %+v", c, er)
	}
	if res := hTpl.waitExec(idTplPath, 5000); res.Status != daemonv1.ExecStatusSucceeded {
		t.Fatalf("tpl-path failed: %+v", res)
	}
	if got, _, _, _ := hTpl.readAllLogs(idTplPath, daemonv1.LogStreamStdout, 1024); strings.TrimSpace(string(got)) != "from-tpl-path" {
		t.Fatalf("tpl-path stdout = %q", string(got))
	}
	const idReqOverride = "33333333-3333-4333-8333-333333333521"
	if c, _, er := hTpl.postExec(daemonv1.ExecRequest{ExecID: idReqOverride, OpKey: "req-path-override", Argv: []string{"my-custom-tool"}, Env: map[string]string{"PATH": toolDir + ":/usr/bin:/bin"}}); c != http.StatusAccepted {
		t.Fatalf("req-path-override submit = %d %+v", c, er)
	}
	if res := hTpl.waitExec(idReqOverride, 5000); res.Status != daemonv1.ExecStatusSucceeded {
		t.Fatalf("req-path-override failed: %+v", res)
	}
}

func TestDaemonExecDefaultWorkdirAndFirstAtomicDirectoryUpload(t *testing.T) {
	makeTarGz := func(name, content string) ([]byte, string) {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(buf.Bytes())
		return buf.Bytes(), hex.EncodeToString(sum[:])
	}
	uploadDir := func(h *execTestHarness, key string, data []byte, sha string) *http.Response {
		req, err := http.NewRequest(http.MethodPost, h.baseURL+daemonv1.UploadPath(key), bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(daemonv1.HeaderProtocol, daemonv1.ProtocolVersion)
		req.Header.Set(daemonv1.HeaderSandboxID, h.sandboxID)
		req.Header.Set(daemonv1.HeaderPodUID, h.podUID)
		req.Header.Set(daemonv1.HeaderUploadMode, daemonv1.UploadModeDirectory)
		req.Header.Set(daemonv1.HeaderUploadTarget, "/work/workspace")
		req.Header.Set(daemonv1.HeaderContentSHA256, sha)
		req.Header.Set(daemonv1.HeaderUploadDeadline, daemonv1.FormatTimestamp(h.deadlineAt))
		req.Header.Set("Content-Type", daemonv1.ContentTypeGzip)
		resp, err := h.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Start with an empty sandbox where /work/workspace has NOT been created yet.
	h := newExecTestHarness(t, nil, 5*time.Minute)
	if err := os.RemoveAll(h.layout.Workspace); err != nil {
		t.Fatal(err)
	}

	// 1. Explicit /work/workspace fails cleanly before upload.
	const idMissing = "33333333-3333-4333-8333-333333333530"
	code, _, errResp := h.postExec(daemonv1.ExecRequest{
		ExecID: idMissing, OpKey: "cwd-missing-before-upload", Cwd: "/work/workspace", Argv: []string{"pwd"},
	})
	if code != http.StatusUnprocessableEntity || errResp.Code != daemonv1.ErrCodeExecCwdMissing {
		t.Fatalf("expected 422 EXEC_CWD_MISSING before upload, got %d %+v", code, errResp)
	}

	// 2. New template default /work works immediately on empty sandbox without creating workspace.
	const idWork = "33333333-3333-4333-8333-333333333531"
	code, _, errResp = h.postExec(daemonv1.ExecRequest{
		ExecID: idWork, OpKey: "default-work-empty", Cwd: "/work", Argv: []string{"sh", "-c", "test ! -e ./workspace && echo ok-in-work"},
	})
	if code != http.StatusAccepted {
		t.Fatalf("exec in /work submit = %d %+v", code, errResp)
	}
	if st := h.waitExec(idWork, 5000); st.Status != daemonv1.ExecStatusSucceeded {
		t.Fatalf("exec in /work failed: %+v", st)
	}

	// 3. First directory upload to /work/workspace still succeeds atomically after /work exec.
	archive, archiveSHA := makeTarGz("hello.txt", "uploaded-ok")
	resp := uploadDir(h, "first-dir-upload", archive, archiveSHA)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("first directory upload after /work exec failed: %d %s", resp.StatusCode, body)
	}

	// 4. Subsequent exec in /work/workspace now succeeds and reads uploaded content.
	const idAfter = "33333333-3333-4333-8333-333333333532"
	code, _, errResp = h.postExec(daemonv1.ExecRequest{
		ExecID: idAfter, OpKey: "cwd-after-upload", Cwd: "/work/workspace", Argv: []string{"cat", "hello.txt"},
	})
	if code != http.StatusAccepted {
		t.Fatalf("exec in /work/workspace after upload submit = %d %+v", code, errResp)
	}
	if st := h.waitExec(idAfter, 5000); st.Status != daemonv1.ExecStatusSucceeded {
		t.Fatalf("exec in /work/workspace after upload failed: %+v", st)
	}
	if got, _, _, _ := h.readAllLogs(idAfter, daemonv1.LogStreamStdout, 1024); string(got) != "uploaded-ok" {
		t.Fatalf("unexpected uploaded content: %q", string(got))
	}
}

// Group 3 (Real Linux PID 1 namespace): spawns this test binary inside unshare -Urpf
// so os.Getpid() == 1, then runs a double-fork + setsid grandchild holding stdout open
// and proves PID 1 kills & reaps all detached descendants until ECHILD (reapClean=true).
func TestDaemonExecLinuxPID1OrphanAndSetsidReap(t *testing.T) {
	if os.Getenv("AP_TEST_PID1_CHILD") == "1" {
		if os.Getpid() != 1 {
			t.Fatalf("expected PID 1 inside namespace, got %d", os.Getpid())
		}
		h := newExecTestHarness(t, &ExecConfig{ReapTimeout: 3 * time.Second}, 5*time.Minute)
		const idOrphan = "33333333-3333-4333-8333-333333333601"
		code, _, errResp := h.postExec(daemonv1.ExecRequest{
			ExecID: idOrphan, OpKey: "pid1-orphan",
			// The leader cannot exit successfully until PID 1 reaps the short-lived
			// orphan. The detached worker must survive until leader exit, holding stdout.
			Argv: []string{"sh", "-ec", `
 sh -c 'sleep 0.1 & echo $! > short; setsid sleep 30 & echo $! > worker'
 short=$(cat short); worker=$(cat worker)
 for i in $(seq 1 60); do
   if [ ! -e /proc/$short ]; then kill -0 "$worker"; exit 0; fi
   sleep 0.05
 done
 exit 7`},
		})
		if code != http.StatusAccepted {
			t.Fatalf("pid1 submit = %d %+v", code, errResp)
		}
		st := h.waitExec(idOrphan, 5000)
		if st.Status != daemonv1.ExecStatusSucceeded || st.ReapClean == nil || !*st.ReapClean {
			t.Fatalf("PID 1 failed to cleanly reap setsid/double-fork descendant: %+v", st)
		}
		// Kill while a detached child holds stdout. The leader's status must
		// still come from cmd.Wait, and a later round must be safe to start.
		const killID = "33333333-3333-4333-8333-333333333603"
		if code, _, e := h.postExec(daemonv1.ExecRequest{ExecID: killID, OpKey: "pid1-kill", Argv: []string{"sh", "-c", "setsid sleep 30 & wait"}}); code != http.StatusAccepted {
			t.Fatalf("submit kill case: %d %v", code, e)
		}
		h.doReq(t.Context(), http.MethodPost, daemonv1.ExecKillPath(killID), map[string]int{"gracePeriodSeconds": 0})
		if killed := h.waitExec(killID, 5000); killed.Status != daemonv1.ExecStatusCancelled || killed.ReapClean == nil || !*killed.ReapClean {
			t.Fatalf("kill: %+v", killed)
		}
		// Subsequent round succeeds cleanly on the same PID 1 daemon.
		const idNext = "33333333-3333-4333-8333-333333333602"
		code2, _, _ := h.postExec(daemonv1.ExecRequest{ExecID: idNext, OpKey: "pid1-next", Argv: []string{"echo", "clean-next"}})
		if code2 != http.StatusAccepted {
			t.Fatalf("pid1 next round submit = %d", code2)
		}
		if st2 := h.waitExec(idNext, 5000); st2.Status != daemonv1.ExecStatusSucceeded {
			t.Fatalf("pid1 next round failed: %+v", st2)
		}
		return
	}

	unshareBin, err := exec.LookPath("unshare")
	if err != nil {
		t.Skip("unshare binary not available")
	}
	probe := exec.CommandContext(t.Context(), unshareBin, "-Urpf", "--mount-proc", "--", "true")
	probe.Env = append(os.Environ(), "LC_ALL=C")
	if output, err := probe.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(output))
		if strings.Contains(msg, "Operation not permitted") || strings.Contains(msg, "Permission denied") {
			t.Skipf("namespace creation denied by host policy: %s", msg)
		}
		t.Fatalf("unshare preflight failed: %v: %s", err, msg)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(unshareBin, "-Urpf", "--mount-proc", "--", exe, "-test.v", "-test.run", "^TestDaemonExecLinuxPID1OrphanAndSetsidReap$")
	cmd.Env = append(os.Environ(), "AP_TEST_PID1_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("PID 1 namespace test failed: %v\n%s", err, string(out))
	}
}
