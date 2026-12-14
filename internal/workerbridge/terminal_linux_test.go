//go:build linux

package workerbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTerminalRejectsStalePodBeforeActivation(t *testing.T) {
	broker := &terminalBroker{ctx: context.Background(), workerID: "ctr-current", uid: "pod-current"}
	for _, uid := range []string{"pod-old", "pod-current"} {
		req := httptest.NewRequest(http.MethodGet, "https://worker/v1/terminal", nil)
		req.Header.Set("X-AP-Worker-ID", "ctr-current")
		req.Header.Set("X-AP-Pod-UID", uid)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", terminalUpgrade)
		req.Header.Set(terminalLaunchHeader, terminalLaunch)
		status := http.StatusNotFound
		if uid != broker.uid {
			req.Header.Set("X-AP-Terminal-Start", "1")
			status = http.StatusForbidden
		}
		reply := httptest.NewRecorder()
		broker.ServeHTTP(reply, req)
		if reply.Header().Get(terminalLaunchHeader) != "" {
			t.Fatal("an unaccepted upgrade advertised launch support")
		}
		if reply.Code != status || broker.process != nil {
			t.Fatalf("%s: status %d, activated %t", uid, reply.Code, broker.process != nil)
		}
	}
}

func TestTerminalRejectsUnnegotiatedNativeLaunch(t *testing.T) {
	broker := &terminalBroker{ctx: context.Background(), workerID: "ctr-current", uid: "pod-current"}
	req := httptest.NewRequest(http.MethodGet, "https://worker/v1/terminal", nil)
	req.Header.Set("X-AP-Worker-ID", broker.workerID)
	req.Header.Set("X-AP-Pod-UID", broker.uid)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", terminalUpgrade)
	req.Header.Set("X-AP-Terminal-Start", "1")
	reply := httptest.NewRecorder()
	broker.ServeHTTP(reply, req)
	if reply.Code != http.StatusPreconditionFailed || broker.process != nil {
		t.Fatalf("legacy request entered native terminal launch: status %d, activated %t", reply.Code, broker.process != nil)
	}
}

func TestTerminalNativeLaunchOptions(t *testing.T) {
	mode := "--" + terminalLaunch
	argv := []string{"./wrap", "--", "/bin/printf", "%s", "one argument; $(literal)"}
	env, got, err := terminalLaunchOptions(append([]string{mode, "PROFILE_FLAG=--name=a b", "--"}, argv...))
	if err != nil || !slices.Equal(env, []string{"PROFILE_FLAG=--name=a b"}) || !slices.Equal(got, argv) {
		t.Fatalf("launch lost argv or env boundaries: %v, %v, %v", env, got, err)
	}
	t.Setenv("SHELL", "/bin/sh")
	defaultShell := []string{"/bin/sh"}
	for _, args := range [][]string{nil, {mode, "PROFILE_FLAG=", "--"}} {
		if _, got, err := terminalLaunchOptions(args); err != nil || !slices.Equal(got, defaultShell) {
			t.Fatalf("default shell changed: %v, %v", got, err)
		}
	}
	for _, tt := range []struct {
		name string
		args []string
	}{
		{"unknown mode", []string{"--real-agent", "--"}},
		{"missing separator", []string{mode, "PROFILE_FLAG=value"}},
		{"reserved key", []string{mode, "PASEO_TERMINAL_ID=forged", "--"}},
		{"reserved binding", []string{mode, "PASEO_ACTIVITY_BINDING=forged", "--"}},
		{"duplicate key", []string{mode, "A=a", "A=b", "--"}},
		{"invalid name", []string{mode, "1A=a", "--"}},
		{"invalid command", []string{mode, "--", "--bind"}},
		{"NUL", []string{mode, "--", "printf", "a\x00b"}},
		{"byte limit", []string{mode, "A=" + strings.Repeat("字", terminalLaunchBytes/2), "--"}},
		{"argv limit", append([]string{mode, "--", "printf"}, make([]string, terminalLaunchArgv)...)},
		{"env limit", append(append([]string{mode}, make([]string, terminalLaunchEnv+1)...), "--")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, _, err := terminalLaunchOptions(tt.args); err == nil {
				t.Fatal("invalid launch accepted")
			}
		})
	}
}

type pausableStreamWriter struct {
	header      http.Header
	mu          sync.Mutex
	code        int
	buf         bytes.Buffer
	readyOnce   sync.Once
	ready       chan struct{}
	pauseFirst  bool
	pausedOnce  sync.Once
	paused      chan struct{}
	release     chan struct{}
}

func newPausableStreamWriter(pauseFirst bool) *pausableStreamWriter {
	return &pausableStreamWriter{
		header:     make(http.Header),
		ready:      make(chan struct{}),
		pauseFirst: pauseFirst,
		paused:     make(chan struct{}),
		release:    make(chan struct{}),
	}
}

func (w *pausableStreamWriter) Header() http.Header { return w.header }

func (w *pausableStreamWriter) WriteHeader(code int) {
	w.mu.Lock()
	if w.code == 0 {
		w.code = code
	}
	w.mu.Unlock()
}

func (w *pausableStreamWriter) Flush() {
	w.readyOnce.Do(func() { close(w.ready) })
}

func (w *pausableStreamWriter) SetWriteDeadline(time.Time) error { return nil }

func (w *pausableStreamWriter) Write(p []byte) (int, error) {
	if w.pauseFirst {
		blocked := false
		w.pausedOnce.Do(func() {
			blocked = true
			close(w.paused)
		})
		if blocked {
			<-w.release
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *pausableStreamWriter) bodyBytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]byte(nil), w.buf.Bytes()...)
}

func setupActivityBrokerFixture(t *testing.T, terminalIDs []string) (*terminalBroker, string) {
	t.Helper()
	home := t.TempDir()
	actDir := filepath.Join(home, "activity")
	if err := os.MkdirAll(actDir, 0700); err != nil {
		t.Fatal(err)
	}
	token := strings.Repeat("a", 43)
	epoch := "epoch-1"
	for _, id := range terminalIDs {
		raw, err := json.Marshal(terminalActivityBinding{TerminalID: id, Token: token, Epoch: epoch})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(actDir, id), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})
	broker := &terminalBroker{
		ctx:               context.Background(),
		workerID:          "ctr-activity",
		uid:               "pod-activity",
		process:           &terminalProcess{home: home},
		controller:        serverConn,
		activityAvailable: true,
		activityEpoch:     epoch,
		activityStreamKey: "stream-secret-key",
	}
	return broker, token
}

func postActivityReport(broker *terminalBroker, terminalID, token, state string) int {
	body, _ := json.Marshal(terminalActivityReport{TerminalID: terminalID, Token: token, State: state})
	req := httptest.NewRequest(http.MethodPost, "http://unix/activity", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	broker.receiveTerminalActivity(rec, req)
	return rec.Code
}

func TestTerminalActivityBurstBufferingAndOverflow(t *testing.T) {
	ids := make([]string, 34)
	for i := range ids {
		ids[i] = "term-" + strings.Repeat("0", 2-len(strings.TrimLeft(string(rune('0'+i/10))+string(rune('0'+i%10)), ""))) + string(rune('0'+i/10)) + string(rune('0'+i%10))
	}
	broker, token := setupActivityBrokerFixture(t, ids)
	streamCtx, cancelStream := context.WithCancel(context.Background())
	defer cancelStream()
	writer := newPausableStreamWriter(true)
	req := httptest.NewRequest(http.MethodGet, "https://worker"+codexActivityEvents, nil).WithContext(streamCtx)
	req.Header.Set("X-AP-Worker-ID", broker.workerID)
	req.Header.Set("X-AP-Pod-UID", broker.uid)
	req.Header.Set(codexActivityStreamHeader, broker.activityStreamKey)
	done := make(chan struct{})
	go func() {
		defer close(done)
		broker.ServeHTTP(writer, req)
	}()
	<-writer.ready

	// First report wakes the stream writer and blocks inside Write().
	if code := postActivityReport(broker, ids[0], token, "running"); code != http.StatusNoContent {
		t.Fatalf("first report status = %d, want 204", code)
	}
	<-writer.paused

	// Next 32 reports fill the 32-slot buffer without blocking and all return 204.
	for i := 1; i <= 32; i++ {
		if code := postActivityReport(broker, ids[i], token, "running"); code != http.StatusNoContent {
			t.Fatalf("buffered report %d status = %d, want 204", i, code)
		}
	}
	// Overflow past the 32-slot buffer returns 503 immediately without blocking.
	if code := postActivityReport(broker, ids[33], token, "running"); code != http.StatusServiceUnavailable {
		t.Fatalf("overflow report status = %d, want 503", code)
	}

	close(writer.release)
	deadline := time.After(2 * time.Second)
	for {
		lines := strings.Split(strings.TrimSpace(string(writer.bodyBytes())), "\n")
		if len(lines) == 33 && lines[0] != "" {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for 33 reports, got %d", len(lines))
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancelStream()
	<-done

	dec := json.NewDecoder(bytes.NewReader(writer.bodyBytes()))
	for i := 0; i < 33; i++ {
		var got terminalActivityReport
		if err := dec.Decode(&got); err != nil {
			t.Fatalf("decode report %d: %v", i, err)
		}
		if got.TerminalID != ids[i] {
			t.Fatalf("report %d out of order: got %s, want %s", i, got.TerminalID, ids[i])
		}
	}
}

func TestTerminalActivityDisableRejectsReconnectAndDropsBufferedFrames(t *testing.T) {
	ids := []string{"term-00", "term-01", "term-02", "term-03"}
	broker, token := setupActivityBrokerFixture(t, ids)
	writer := newPausableStreamWriter(true)
	req := httptest.NewRequest(http.MethodGet, "https://worker"+codexActivityEvents, nil)
	req.Header.Set("X-AP-Worker-ID", broker.workerID)
	req.Header.Set("X-AP-Pod-UID", broker.uid)
	req.Header.Set(codexActivityStreamHeader, broker.activityStreamKey)
	done := make(chan struct{})
	go func() {
		defer close(done)
		broker.ServeHTTP(writer, req)
	}()
	<-writer.ready

	if code := postActivityReport(broker, ids[0], token, "running"); code != http.StatusNoContent {
		t.Fatalf("initial report status = %d, want 204", code)
	}
	<-writer.paused
	for _, id := range ids[1:] {
		if code := postActivityReport(broker, id, token, "idle"); code != http.StatusNoContent {
			t.Fatalf("buffered report %s status = %d, want 204", id, code)
		}
	}

	// DELETE /v1/terminal/codex-hooks revokes activityEpoch and closes the stream
	// even if the external hook file uninstall script is unavailable in unit tests.
	delReq := httptest.NewRequest(http.MethodDelete, "https://worker"+codexActivityHooks, nil)
	delReq.Header.Set("X-AP-Worker-ID", broker.workerID)
	delReq.Header.Set("X-AP-Pod-UID", broker.uid)
	delReq.Header.Set(terminalLaunchHeader, terminalLaunch)
	delRec := httptest.NewRecorder()
	broker.ServeHTTP(delRec, delReq)

	// Unblock writer; the closed stream must stop without flushing buffered stale frames.
	close(writer.release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not exit after disable")
	}

	lines := strings.Split(strings.TrimSpace(string(writer.bodyBytes())), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], `"terminalId":"term-00"`) {
		t.Fatalf("closed stream leaked stale buffered frames: %q", string(writer.bodyBytes()))
	}

	// Reconnecting with the old stream key after disable returns 409 Conflict.
	reconnect := httptest.NewRequest(http.MethodGet, "https://worker"+codexActivityEvents, nil)
	reconnect.Header.Set("X-AP-Worker-ID", broker.workerID)
	reconnect.Header.Set("X-AP-Pod-UID", broker.uid)
	reconnect.Header.Set(codexActivityStreamHeader, broker.activityStreamKey)
	rec := httptest.NewRecorder()
	broker.ServeHTTP(rec, reconnect)
	if rec.Code != http.StatusConflict {
		t.Fatalf("reconnect after disable status = %d, want 409", rec.Code)
	}

	// Wrong key still gets 403 Forbidden.
	badKey := httptest.NewRequest(http.MethodGet, "https://worker"+codexActivityEvents, nil)
	badKey.Header.Set("X-AP-Worker-ID", broker.workerID)
	badKey.Header.Set("X-AP-Pod-UID", broker.uid)
	badKey.Header.Set(codexActivityStreamHeader, "wrong-key")
	badRec := httptest.NewRecorder()
	broker.ServeHTTP(badRec, badKey)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("wrong stream key status = %d, want 403", badRec.Code)
	}
}
