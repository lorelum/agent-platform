package workerbridge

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
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/sys/unix"
)

func TestOMPLaunchPrompt(t *testing.T) {
	prompt := "- Keep the workspace clean.\n- Use the current model."
	args, err := ompArgs(ompStart{Mode: "ask", Model: "fixture-model", AppendSystemPrompt: prompt})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--mode", "rpc-ui", "--approval-mode", "always-ask", "--extension", ompExtension, "--model", "fixture-model", "--append-system-prompt=" + prompt}
	if !slices.Equal(args, want) {
		t.Fatalf("native argv = %q, want %q", args, want)
	}
	if _, err := ompArgs(ompStart{AppendSystemPrompt: "invalid\x00prompt"}); err == nil {
		t.Fatal("accepted NUL in native argv")
	}
}

func TestBridge(t *testing.T) {
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	defer unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 0, 0, 0, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	namespaced := os.Getenv("WORKER_BRIDGE_TEST_PID_NAMESPACE") == "1"
	pidSocket, err := net.ListenUnix("unix", &net.UnixAddr{Name: fmt.Sprintf("@ap-bridge-test-%d", os.Getpid()), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer pidSocket.Close()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	drainDir := filepath.Join(root, "drain")
	if err := os.Mkdir(drainDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "outside")); err != nil {
		t.Fatal(err)
	}
	serverTLS, trusted, wrongRole, wrongPurpose := testTLS(t, "fixture-pod")
	b := &bridge{ctx: ctx, uid: "fixture-pod", workspace: root, slots: make(chan struct{}, maxConnections), fatal: make(chan error, 1)}
	var launches atomic.Int32
	b.command = func(req startRequest, dir *os.File) (*exec.Cmd, error) {
		launches.Add(1)
		fixed, err := fixedCommand(req, dir)
		if err != nil {
			return nil, err
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestProviderFixture$")
		cmd.Dir = fixed.Dir
		mode := "tails"
		if req.Codex != nil && req.Codex.Goals {
			mode = "blocked"
		}
		if req.CWD == drainDir {
			mode = "drain"
		}
		cmd.Env = append(fixed.Env, "BRIDGE_TEST_FIXTURE="+mode)
		cmd.Env = append(cmd.Env, "BRIDGE_TEST_PID_SOCKET="+pidSocket.Addr().String())
		if namespaced {
			cmd.Env = append(cmd.Env, "BRIDGE_TEST_DETACH=1")
			cmd = namespaceCommand("/usr/bin/bwrap", cmd)
		}
		return cmd, nil
	}
	t.Setenv("IPC_TOKEN_FILE", "fixture-ipc-path")
	t.Setenv("WORKER_BRIDGE_TLS_KEY", "fixture-key-path")
	t.Setenv("PASEO_HOME", "/root/.paseo")
	t.Setenv("PASEO_HOST", "unix:///fixture-owner.sock")
	t.Setenv("PASEO_PASSWORD", "fixture-owner-password")
	t.Setenv("OPENAI_BASE_URL", "http://fixture.invalid/v1")
	srv := httptest.NewUnstartedServer(http.HandlerFunc(b.serve))
	srv.TLS = serverTLS
	srv.StartTLS()
	defer srv.Close()
	address := "wss" + srv.URL[len("https"):] + endpoint
	dial := func(cert *tls.Certificate, protocol string) (*websocket.Conn, error) {
		tlsCfg := trusted.Clone()
		if cert != nil {
			tlsCfg.Certificates = []tls.Certificate{*cert}
		} else {
			tlsCfg.Certificates = nil
		}
		transport := &http.Transport{TLSClientConfig: tlsCfg}
		t.Cleanup(transport.CloseIdleConnections)
		ws, _, err := websocket.Dial(ctx, address, &websocket.DialOptions{
			HTTPClient: &http.Client{Transport: transport}, Subprotocols: []string{protocol},
		})
		if ws != nil {
			ws.SetReadLimit(maxData + 1)
			t.Cleanup(func() { ws.CloseNow() })
		}
		return ws, err
	}
	start := startRequest{Type: "START", PodUID: b.uid, CWD: project, Launch: "codex-app-server"}
	connect := func(t *testing.T) *websocket.Conn {
		t.Helper()
		ws, err := dial(&trusted.Certificates[0], subprotocol)
		if err != nil {
			t.Fatal(err)
		}
		return ws
	}
	reserve := func(t *testing.T, key string) (*websocket.Conn, control) {
		t.Helper()
		ws := connect(t)
		writeJSON(t, ctx, ws, prepareRequest{Type: "PREPARE_START", PodUID: b.uid, Launch: start.Launch, WriterKey: key})
		return ws, readControl(t, ctx, ws)
	}
	var opening int
	open := func(t *testing.T, req startRequest) *websocket.Conn {
		t.Helper()
		opening++
		ws, frame := reserve(t, fmt.Sprintf("fixture-%d", opening))
		if frame.Type != "START_PREPARED" {
			t.Fatalf("prepare: %+v", frame)
		}
		writeJSON(t, ctx, ws, req)
		return ws
	}

	t.Run("TLS and target before spawn", func(t *testing.T) {
		for _, cert := range []*tls.Certificate{nil, wrongRole, wrongPurpose} {
			if ws, err := dial(cert, subprotocol); err == nil {
				ws.CloseNow()
				t.Fatal("unauthorized TLS peer upgraded")
			}
		}
		if ws, err := dial(&trusted.Certificates[0], "ap-worker-bridge.v1"); err == nil {
			ws.CloseNow()
			t.Fatal("unsupported major upgraded")
		}
		ws := connect(t)
		writeJSON(t, ctx, ws, start)
		if frame := readControl(t, ctx, ws); frame.Type != "START_FAILED" || frame.Error != "invalid_start" {
			t.Fatalf("bare START bypassed reservation: %+v", frame)
		}
		bad := start
		bad.PodUID = "different-pod"
		ws = open(t, bad)
		frame := readControl(t, ctx, ws)
		if frame.Type != "START_FAILED" || frame.Error != "target_mismatch" {
			t.Fatalf("wrong target: %+v", frame)
		}
		bad = start
		bad.CWD = filepath.Join(root, "outside")
		ws = open(t, bad)
		frame = readControl(t, ctx, ws)
		if frame.Type != "START_FAILED" || frame.Error != "invalid_workspace" {
			t.Fatalf("symlink outside workspace: %+v", frame)
		}
		if n := launches.Load(); n != 0 {
			t.Fatalf("queued %d launches for rejected peers", n)
		}
	})

	t.Run("stdin credit, tail bytes, both EOFs and actual exit", func(t *testing.T) {
		ws := open(t, start)
		wantStarted(t, ctx, ws)
		packet := append([]byte{stdinTag}, bytes.Repeat([]byte{0, 0xf0, 0x9f, 0x9a, 0x80}, 3000)...)
		writeData(t, ctx, ws, packet)
		frame := readControl(t, ctx, ws)
		if frame.Type != "STDIN_CREDIT" || frame.Bytes != len(packet)-1 {
			t.Fatalf("first credit: %+v", frame)
		}
		writeData(t, ctx, ws, packet)
		writeJSON(t, ctx, ws, control{Type: "STDIN_EOF"})
		out, errOut, result := collect(t, ctx, ws)
		wantOut := append(append([]byte(nil), packet[1:]...), packet[1:]...)
		wantOut = append(wantOut, []byte("\n"+project+"\nhttp://fixture.invalid/v1\nstdout-tail")...)
		if !bytes.Equal(out, wantOut) {
			t.Fatalf("stdout lost bytes or cwd/env: len=%d want=%d tail=%q", len(out), len(wantOut), out[max(0, len(out)-100):])
		}
		if want := bytes.Repeat([]byte("stderr-tail\x00"), 5000); !bytes.Equal(errOut, want) {
			t.Fatalf("stderr truncated: %d", len(errOut))
		}
		if result.Reason != "exit" || result.ExitCode == nil || *result.ExitCode != 7 || result.Signal != 0 {
			t.Fatalf("bad wait result: %+v", result)
		}
	})

	t.Run("stop behind a full stdin with a pipe-holding descendant", func(t *testing.T) {
		req := start
		req.Codex = &codexStart{Goals: true}
		ws := open(t, req)
		wantStarted(t, ctx, ws)
		pids := fixturePIDs(t, pidSocket)
		writeData(t, ctx, ws, append([]byte{stdinTag}, bytes.Repeat([]byte("x"), maxData)...))
		writeJSON(t, ctx, ws, control{Type: "STDIN_EOF"})
		stopCtx, stop := context.WithTimeout(ctx, 4*time.Second)
		defer stop()
		writeJSON(t, stopCtx, ws, control{Type: "TERMINATE"})
		_, _, result := collect(t, stopCtx, ws)
		if result.Reason != "terminated" || result.Signal != int(syscall.SIGKILL) || result.ExitCode != nil {
			t.Fatalf("bad terminate result: %+v", result)
		}
		assertAbsent(t, pids...)
	})

	t.Run("disconnect, natural exit and an adjacent connection", func(t *testing.T) {
		request := start
		request.Codex = &codexStart{Goals: true}
		neighbor := open(t, request)
		wantStarted(t, ctx, neighbor)
		neighborPIDs := fixturePIDs(t, pidSocket)

		const lostWriter = "lost-writer"
		lost, frame := reserve(t, lostWriter)
		if frame.Type != "START_PREPARED" {
			t.Fatalf("prepare lost writer: %+v", frame)
		}
		// A new Central connection cannot START while the old START is delayed.
		_, frame = reserve(t, lostWriter)
		if frame.Type != "START_FAILED" || frame.Error != "writer_busy" {
			t.Fatalf("concurrent prepare bypassed pending START: %+v", frame)
		}
		writeJSON(t, ctx, lost, request)
		wantStarted(t, ctx, lost)
		lostPIDs := fixturePIDs(t, pidSocket)
		_, frame = reserve(t, lostWriter)
		if frame.Type != "START_FAILED" || frame.Error != "writer_busy" {
			t.Fatalf("concurrent prepare bypassed live writer: %+v", frame)
		}
		lost.CloseNow()
		deadline := time.Now().Add(stdinGrace + reapLimit + time.Second)
		for {
			replacement, frame := reserve(t, lostWriter)
			if frame.Type == "START_PREPARED" {
				assertAbsent(t, lostPIDs...)
				replacement.CloseNow()
				break
			}
			if frame.Type != "START_FAILED" || frame.Error != "writer_busy" || time.Now().After(deadline) {
				t.Fatalf("no same-key reservation after disconnect and reap: %+v", frame)
			}
			time.Sleep(10 * time.Millisecond)
		}

		request.CWD = drainDir
		for _, tc := range []struct{ control, reason string }{
			{"STDIN_EOF", "exit"},
			{"TERMINATE", "terminated"},
		} {
			ws := open(t, request)
			wantStarted(t, ctx, ws)
			pids := fixturePIDs(t, pidSocket)
			writeJSON(t, ctx, ws, control{Type: tc.control})
			stdout, stderr, result := collect(t, ctx, ws)
			if string(stdout) != "stdout-tail" || string(stderr) != "stderr-tail" ||
				result.Reason != tc.reason || result.ExitCode == nil || *result.ExitCode != 23 || result.Signal != 0 {
				t.Fatalf("%s output/wait: stdout=%q stderr=%q result=%+v", tc.control, stdout, stderr, result)
			}
			assertAbsent(t, pids...)
		}
		for _, pid := range neighborPIDs {
			if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); err != nil {
				t.Fatalf("adjacent connection lost PID %d: %v", pid, err)
			}
		}
		writeJSON(t, ctx, neighbor, control{Type: "TERMINATE"})
		_, _, result := collect(t, ctx, neighbor)
		if result.Reason != "terminated" || result.Signal != int(syscall.SIGKILL) {
			t.Fatalf("adjacent connection failed to stop: %+v", result)
		}
		assertAbsent(t, neighborPIDs...)
	})
	select {
	case err := <-b.fatal:
		t.Fatal(err)
	default:
	}
}

func TestProviderFixture(t *testing.T) {
	mode := os.Getenv("BRIDGE_TEST_FIXTURE")
	switch mode {
	case "":
		return
	case "tails":
		data, err := io.ReadAll(os.Stdin)
		cwd, cwdErr := os.Getwd()
		if err != nil || cwdErr != nil || os.Getenv("IPC_TOKEN_FILE") != "" || os.Getenv("WORKER_BRIDGE_TLS_KEY") != "" ||
			os.Getenv("PASEO_HOME") != "" || os.Getenv("PASEO_HOST") != "" || os.Getenv("PASEO_PASSWORD") != "" {
			os.Exit(99)
		}
		if os.Getenv("BRIDGE_TEST_DETACH") == "1" {
			info, err := os.Stat("/root/.paseo")
			if err != nil || info.Mode().Perm() != 0700 {
				os.Exit(94)
			}
			cache, err := os.OpenFile("/root/.paseo/cli-client-id", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil || cache.Close() != nil {
				os.Exit(94)
			}
		}
		done := make(chan struct{})
		go func() { os.Stderr.Write(bytes.Repeat([]byte("stderr-tail\x00"), 5000)); os.Stderr.Close(); close(done) }()
		os.Stdout.Write(data)
		fmt.Fprintf(os.Stdout, "\n%s\n%s\nstdout-tail", cwd, os.Getenv("OPENAI_BASE_URL"))
		<-done
		os.Exit(7)
	case "blocked", "drain":
		signal.Ignore(syscall.SIGTERM)
		if mode == "blocked" {
			if _, err := unix.FcntlInt(os.Stdin.Fd(), unix.F_SETPIPE_SZ, 4096); err != nil {
				os.Exit(96)
			}
		}
		reportFixturePID()
		for _, keepPipes := range []bool{true, false} {
			cmd := exec.Command(os.Args[0], "-test.run=^TestProviderFixture$")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: os.Getenv("BRIDGE_TEST_DETACH") == "1"}
			cmd.Env = []string{"BRIDGE_TEST_FIXTURE=descendant", "BRIDGE_TEST_PID_SOCKET=" + os.Getenv("BRIDGE_TEST_PID_SOCKET")}
			if keepPipes {
				cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			}
			if err := cmd.Start(); err != nil {
				os.Exit(98)
			}
		}
		if mode == "blocked" {
			time.Sleep(time.Minute)
		}
		io.Copy(io.Discard, os.Stdin)
		fmt.Fprint(os.Stdout, "stdout-tail")
		fmt.Fprint(os.Stderr, "stderr-tail")
		os.Exit(23)
	case "descendant":
		signal.Ignore(syscall.SIGTERM)
		reportFixturePID()
		time.Sleep(time.Minute)
		os.Exit(0)
	default:
		os.Exit(97)
	}
}

func assertAbsent(t *testing.T, pids ...int) {
	t.Helper()
	for _, pid := range pids {
		if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); !os.IsNotExist(err) {
			t.Fatalf("reap was confirmed while PID %d still existed: %v", pid, err)
		}
	}
}

func reportFixturePID() {
	conn, err := net.Dial("unix", os.Getenv("BRIDGE_TEST_PID_SOCKET"))
	if err != nil {
		os.Exit(95)
	}
	conn.Close()
}

func fixturePIDs(t *testing.T, listener *net.UnixListener) []int {
	t.Helper()
	if err := listener.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	pids := make([]int, 0, 3)
	for range 3 {
		conn, err := listener.AcceptUnix()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := conn.SyscallConn()
		if err != nil {
			conn.Close()
			t.Fatal(err)
		}
		var cred *unix.Ucred
		var sockErr error
		err = raw.Control(func(fd uintptr) {
			cred, sockErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		})
		conn.Close()
		if err != nil || sockErr != nil || cred.Pid <= 0 {
			t.Fatalf("get fixture PID in test namespace: %v / %v", err, sockErr)
		}
		pids = append(pids, int(cred.Pid))
	}
	return pids
}

func wantStarted(t *testing.T, ctx context.Context, ws *websocket.Conn) {
	t.Helper()
	if f := readControl(t, ctx, ws); f.Type != "STARTED" || f.Bytes != maxData {
		t.Fatalf("expected initial credit: %+v", f)
	}
}

func writeJSON(t *testing.T, ctx context.Context, ws *websocket.Conn, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err == nil {
		err = ws.Write(ctx, websocket.MessageText, data)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func writeData(t *testing.T, ctx context.Context, ws *websocket.Conn, data []byte) {
	t.Helper()
	if err := ws.Write(ctx, websocket.MessageBinary, data); err != nil {
		t.Fatal(err)
	}
}

func readControl(t *testing.T, ctx context.Context, ws *websocket.Conn) control {
	t.Helper()
	kind, data, err := ws.Read(ctx)
	var f control
	if err != nil || kind != websocket.MessageText || decodeControl(data, &f) != nil {
		t.Fatalf("read control: %q %v", data, err)
	}
	return f
}

func collect(t *testing.T, ctx context.Context, ws *websocket.Conn) ([]byte, []byte, control) {
	t.Helper()
	var data [2][]byte
	var eof [2]bool
	for {
		kind, msg, err := ws.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if kind == websocket.MessageBinary {
			if len(msg) < 2 || msg[0] < stdoutTag || msg[0] > stderrTag {
				t.Fatalf("invalid packet %x", msg)
			}
			i := msg[0] - stdoutTag
			if eof[i] {
				t.Fatalf("bytes after stream %d EOF", i)
			}
			data[i] = append(data[i], msg[1:]...)
			continue
		}
		var f control
		if err := decodeControl(msg, &f); err != nil {
			t.Fatal(err)
		}
		switch f.Type {
		case "STDOUT_EOF", "STDERR_EOF":
			i := 0
			if f.Type == "STDERR_EOF" {
				i = 1
			}
			if eof[i] {
				t.Fatalf("duplicate stream %d EOF", i)
			}
			eof[i] = true
		case "STDIN_CREDIT":
			if f.Bytes != 15000 {
				t.Fatalf("unexpected stdin credit: %+v", f)
			}
		case "FINISHED":
			if !eof[0] || !eof[1] {
				t.Fatal("FINISHED preceded stream EOF")
			}
			return data[0], data[1], f
		default:
			t.Fatalf("unexpected control: %+v", f)
		}
	}
}

func testTLS(t *testing.T, uid string) (*tls.Config, *tls.Config, *tls.Certificate, *tls.Certificate) {
	t.Helper()
	key := func() *ecdsa.PrivateKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	var serial int64
	makeCert := func(uri string, ca *x509.Certificate, signer *ecdsa.PrivateKey, usages ...x509.ExtKeyUsage) (*x509.Certificate, tls.Certificate) {
		k := key()
		serial++
		tpl := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: usages, KeyUsage: x509.KeyUsageDigitalSignature}
		if ca == nil {
			tpl.IsCA = true
			tpl.BasicConstraintsValid = true
			tpl.KeyUsage |= x509.KeyUsageCertSign
			ca, signer = tpl, k
		}
		if uri != "" {
			parsed, err := url.Parse(uri)
			if err != nil {
				t.Fatal(err)
			}
			tpl.URIs = []*url.URL{parsed}
		}
		if strings.Contains(uri, "/worker/") {
			tpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
		}
		der, err := x509.CreateCertificate(rand.Reader, tpl, ca, k.Public(), signer)
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return leaf, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k, Leaf: leaf}
	}
	ca, caTLS := makeCert("", nil, nil)
	signer := caTLS.PrivateKey.(*ecdsa.PrivateKey)
	_, server := makeCert(identityPrefix+"worker/"+uid, ca, signer, x509.ExtKeyUsageServerAuth)
	_, client := makeCert(identityPrefix+"central", ca, signer, x509.ExtKeyUsageClientAuth)
	_, wrongRole := makeCert(identityPrefix+"different-central", ca, signer, x509.ExtKeyUsageClientAuth)
	_, wrongPurpose := makeCert(identityPrefix+"central", ca, signer)
	fixture := t.TempDir()
	writePEM := func(name, kind string, data []byte) string {
		path := filepath.Join(fixture, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: data}), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	caPath := writePEM("ca.pem", "CERTIFICATE", ca.Raw)
	certPath := writePEM("server.pem", "CERTIFICATE", server.Certificate[0])
	pkcs, err := x509.MarshalPKCS8PrivateKey(server.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := writePEM("server-key.pem", "PRIVATE KEY", pkcs)
	if _, err := workerTLS("different-pod", certPath, keyPath, caPath); err == nil {
		t.Fatal("Worker accepted certificate for different Pod")
	}
	config, err := workerTLS(uid, certPath, keyPath, caPath)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	clientTLS := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool, Certificates: []tls.Certificate{client}, VerifyConnection: func(cs tls.ConnectionState) error {
		return roleCertificate(cs.PeerCertificates[0], identityPrefix+"worker/"+uid, x509.ExtKeyUsageServerAuth)
	}}
	return config, clientTLS, &wrongRole, &wrongPurpose
}
