package workerops

// TCP 传输与 hello 握手测试（#87 验收：五路径 + pending 清理 + 帧超限 +
// apperr.RPCError typed）。fakeTS 在进程内模拟 TS 会话面行为。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// fakeTS 模拟 TS 会话面：每行帧交 handler；handler 返回 false = 关闭该连接。
// startFakeTS 返回地址与 peerEOF：任一连接读循环结束（对端 EOF/错误）即发信号，
// 供「物理断开」断言（review F3）。
func startFakeTS(t *testing.T, handler func(conn net.Conn, line []byte) bool) (string, <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	peerEOF := make(chan struct{}, 8)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				sc := bufio.NewScanner(conn)
				for sc.Scan() {
					if !handler(conn, sc.Bytes()) {
						break
					}
				}
				select {
				case peerEOF <- struct{}{}:
				default:
				}
				_ = conn.Close()
			}(conn)
		}
	}()
	return ln.Addr().String(), peerEOF
}

type fakeReq struct {
	ID     *int            `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func parseFakeReq(line []byte) fakeReq {
	var r fakeReq
	_ = json.Unmarshal(line, &r)
	return r
}

func writeFakeFrame(conn net.Conn, obj any) {
	data, _ := json.Marshal(obj)
	_, _ = conn.Write(append(data, '\n'))
}

func respondFake(conn net.Conn, id int, result any) {
	writeFakeFrame(conn, map[string]any{"id": id, "result": result})
}

func respondFakeErr(conn net.Conn, id int, code int, msg string) {
	writeFakeFrame(conn, map[string]any{"id": id, "error": map[string]any{"code": code, "message": msg}})
}

// errWriter 恒写失败（write 失败路径测试）。
type errWriter struct{}

func (errWriter) Write([]byte) (int, error) { return 0, errors.New("write boom") }

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func TestTCPHelloSuccess(t *testing.T) {
	addr, _ := startFakeTS(t, func(conn net.Conn, line []byte) bool {
		req := parseFakeReq(line)
		switch req.Method {
		case "hello":
			respondFake(conn, *req.ID, map[string]any{
				"ok": true, "protocolVersion": ProtocolVersion,
				"runtimeInstanceId": "ri-test", "runtimeVersion": "0.1.0", "podUID": "pod-1",
			})
		case "ping":
			respondFake(conn, *req.ID, map[string]any{"pong": true, "version": "0.1.0"})
		}
		return true
	})
	c, err := DialTCP(context.Background(), testLogger(), addr)
	if err != nil {
		t.Fatalf("DialTCP: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	hr, err := c.Hello(ctx, "secret-token")
	if err != nil {
		t.Fatalf("Hello: %v", err)
	}
	if !hr.OK || hr.ProtocolVersion != ProtocolVersion || hr.RuntimeInstanceID != "ri-test" || hr.RuntimeVersion != "0.1.0" || hr.PodUID != "pod-1" {
		t.Errorf("HelloResult 不符: %+v", hr)
	}
	if err := c.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}

}

func TestTCPHelloAuthRejected(t *testing.T) {
	addr, _ := startFakeTS(t, func(conn net.Conn, line []byte) bool {
		req := parseFakeReq(line)
		if req.Method == "hello" {
			respondFakeErr(conn, *req.ID, RPCErrAuthRejected, "auth failed")
			return false // 关闭连接
		}
		return true
	})
	c, err := DialTCP(context.Background(), testLogger(), addr)
	if err != nil {
		t.Fatalf("DialTCP: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err = c.Hello(ctx, "wrong-token")
	var rpcErr *apperr.RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != RPCErrAuthRejected {
		t.Fatalf("期望 *apperr.RPCError{code:%d}（errors.As 判定，不解析字符串），得到 %v", RPCErrAuthRejected, err)
	}
	// 服务端随后断开：后续 Call 显式失败（ErrConnectionLost/ErrNotConnected）
	if _, err := c.Call(ctx, "ping", map[string]any{}); err == nil {
		t.Fatal("连接关闭后 Call 应失败")
	}
}

func TestTCPHelloVersionMismatch(t *testing.T) {
	t.Run("error_code", func(t *testing.T) {
		addr, _ := startFakeTS(t, func(conn net.Conn, line []byte) bool {
			req := parseFakeReq(line)
			if req.Method == "hello" {
				respondFakeErr(conn, *req.ID, RPCErrVersionMismatch, "protocolVersion mismatch")
				return false
			}
			return true
		})
		c, err := DialTCP(context.Background(), testLogger(), addr)
		if err != nil {
			t.Fatalf("DialTCP: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		_, err = c.Hello(context.Background(), "tok")
		var rpcErr *apperr.RPCError
		if !errors.As(err, &rpcErr) || rpcErr.Code != RPCErrVersionMismatch {
			t.Fatalf("期望 apperr.RPCError -32002，得到 %v", err)
		}
	})
}

func TestTCPConnectionLostFailsInFlight(t *testing.T) {
	addr, _ := startFakeTS(t, func(conn net.Conn, line []byte) bool {
		req := parseFakeReq(line)
		if req.Method == "ping" {
			_ = conn.Close() // 收到请求即断（不响应）
			return false
		}
		return true
	})
	c, err := DialTCP(context.Background(), testLogger(), addr)
	if err != nil {
		t.Fatalf("DialTCP: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err = c.Call(ctx, "ping", map[string]any{})
	if !errors.Is(err, ErrConnectionLost) {
		t.Fatalf("断连时在途请求必须以 ErrConnectionLost 失败（不得 nil 假成功），得到 %v", err)
	}
	if n := c.engine.pendingCount(); n != 0 {
		t.Errorf("断连后 pending 泄漏: %d", n)
	}
}

func TestTCPFrameTooLarge(t *testing.T) {
	var pushOnce sync.Once
	addr, peerEOF := startFakeTS(t, func(conn net.Conn, line []byte) bool {
		req := parseFakeReq(line)
		if req.Method == "hello" {
			respondFake(conn, *req.ID, map[string]any{"ok": true, "protocolVersion": ProtocolVersion})
			pushOnce.Do(func() {
				big := bytes.Repeat([]byte("a"), MaxFrameBytes+1024)
				_, _ = conn.Write(append(big, '\n'))
			})
		}
		return true
	})
	c, err := DialTCP(context.Background(), testLogger(), addr)
	if err != nil {
		t.Fatalf("DialTCP: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := c.Hello(ctx, "tok"); err != nil {
		t.Fatalf("Hello: %v", err)
	}
	select {
	case <-c.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("帧超限应导致连接断开")
	}
	// 物理断开（review F3）：对端确实观察到读侧结束，不留半开连接
	select {
	case <-peerEOF:
	case <-time.After(2 * time.Second):
		t.Fatal("客户端未物理关闭连接（对端未观察到断开）")
	}
	if _, err := c.Call(ctx, "ping", map[string]any{}); !errors.Is(err, ErrNotConnected) {
		t.Errorf("断开后 Call 应为 ErrNotConnected，得到 %v", err)
	}
}

func TestReadLoopFrameTooLargeError(t *testing.T) {
	e := newFrameEngine(testLogger())
	r, w := io.Pipe()
	go func() {
		big := bytes.Repeat([]byte("a"), MaxFrameBytes+10)
		_, _ = w.Write(append(big, '\n'))
		_ = w.Close()
	}()
	if err := e.readLoop(r, 0); !errors.Is(err, ErrFrameTooLarge) {
		t.Errorf("期望 ErrFrameTooLarge（显式协议错误，非静默 EOF），得到 %v", err)
	}
}

func TestCallPendingCleanupPaths(t *testing.T) {
	e := newFrameEngine(testLogger())
	e.attach(nopWriteCloser{io.Discard})

	// marshal 失败路径
	if _, err := e.Call(context.Background(), "x", make(chan int)); err == nil {
		t.Fatal("不可序列化参数应报错")
	}
	// ctx 超时路径
	tctx, tcancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer tcancel()
	if _, err := e.Call(tctx, "never", map[string]any{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("超时应返回 context.DeadlineExceeded，得到 %v", err)
	}
	if n := e.pendingCount(); n != 0 {
		t.Errorf("marshal/超时路径 pending 泄漏: %d", n)
	}

	// write 失败路径
	e2 := newFrameEngine(testLogger())
	e2.attach(nopWriteCloser{errWriter{}})
	if _, err := e2.Call(context.Background(), "x", map[string]any{}); err == nil {
		t.Fatal("写失败应报错")
	}
	if n := e2.pendingCount(); n != 0 {
		t.Errorf("write 失败路径 pending 泄漏: %d", n)
	}
}

func TestDetachFailsPending(t *testing.T) {
	e := newFrameEngine(testLogger())
	// 写端：对端收到但不响应（静默吞掉）；读端：无任何输入（对端静默）
	drainR, drainW := io.Pipe()
	go func() { _, _ = io.Copy(io.Discard, drainR) }()
	g := e.attach(drainW)
	silentR, _ := io.Pipe()
	go func() { _ = e.readLoop(silentR, g) }()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, err := e.Call(ctx, "ping", nil) // 无人响应 → 在途
		errCh <- err
	}()
	time.Sleep(100 * time.Millisecond)
	e.detach(g, io.EOF)
	select {
	case err := <-errCh:
		if !errors.Is(err, ErrConnectionLost) {
			t.Errorf("detach 应使在途请求以 ErrConnectionLost 失败，得到 %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("在途请求未因 detach 失败")
	}
	if n := e.pendingCount(); n != 0 {
		t.Errorf("detach 后 pending 泄漏: %d", n)
	}
}

func TestDetachGenerationGuard(t *testing.T) {
	e := newFrameEngine(testLogger())
	g1 := e.attach(nopWriteCloser{io.Discard})
	g2 := e.attach(nopWriteCloser{io.Discard})
	e.detach(g1, io.EOF) // 迟到的旧连接断开

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := e.Call(ctx, "ping", nil)
	if errors.Is(err, ErrNotConnected) {
		t.Fatal("迟到 detach 卸载了新连接（代数守卫失效）")
	}
	// 当前代 detach 正常卸载
	e.detach(g2, io.EOF)
	if _, err := e.Call(ctx, "ping", nil); !errors.Is(err, ErrNotConnected) {
		t.Errorf("当前代 detach 后 Call 应为 ErrNotConnected，得到 %v", err)
	}

	// F4：旧代在途请求在 attach 新连接时立即失败（迟到 detach 无需补清理）
	e3 := newFrameEngine(testLogger())
	drainR, drainW := io.Pipe()
	go func() { _, _ = io.Copy(io.Discard, drainR) }()
	g3 := e3.attach(drainW)
	silentR, _ := io.Pipe()
	go func() { _ = e3.readLoop(silentR, g3) }()
	errCh := make(chan error, 1)
	go func() {
		_, err := e3.Call(context.Background(), "ping", nil) // 无人响应 → 在途
		errCh <- err
	}()
	time.Sleep(100 * time.Millisecond)
	e3.attach(nopWriteCloser{io.Discard}) // 新连接接管 → 旧在途立即失败
	select {
	case err := <-errCh:
		if !errors.Is(err, ErrConnectionLost) {
			t.Errorf("attach 应失败旧代在途请求（ErrConnectionLost），得到 %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("attach 新连接未失败旧代在途请求")
	}
}

func TestIPCCancelledQueueLeavesConnectionUsable(t *testing.T) {
	e := newFrameEngine(testLogger())
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	gen := e.attach(conn)
	go func() { _ = e.readLoop(conn, gen) }()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	call := func(ctx context.Context, method string) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := e.Call(ctx, method, nil)
			done <- err
		}()
		return done
	}
	active := call(ctx, "active")
	_ = peer.SetDeadline(time.Now().Add(time.Second))
	reader := bufio.NewReaderSize(peer, 16)
	first, err := reader.ReadByte()
	if err != nil {
		t.Fatal(err)
	}
	queuedCtx, cancelQueued := context.WithCancel(ctx)
	defer cancelQueued()
	queued := call(queuedCtx, "cancelled")
	waitForRPCCount(t, e, 2)
	cancelQueued()
	requireRPCError(t, queued, context.Canceled)
	reply := func(prefix []byte, method string) {
		t.Helper()
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		req := parseFakeReq(append(prefix, line...))
		if req.ID == nil || req.Method != method {
			t.Fatalf("got %q, want %q", req.Method, method)
		}
		respondFake(peer, *req.ID, true)
	}
	reply([]byte{first}, "active")
	requireRPCError(t, active, nil)
	following := call(ctx, "following")
	reply(nil, "following")
	requireRPCError(t, following, nil)
}

func TestIPCWriteCancellation(t *testing.T) {
	for _, replace := range []bool{false, true} {
		name := "cancel blocked write"
		if replace {
			name = "replace blocked connection"
		}
		t.Run(name, func(t *testing.T) {
			e := newFrameEngine(testLogger())
			old, peer := net.Pipe()
			defer old.Close()
			defer peer.Close()
			gen := e.attach(old)
			activeCtx, cancelActive := context.WithCancel(context.Background())
			defer cancelActive()
			active := make(chan error, 1)
			go func() {
				_, err := e.Call(activeCtx, "active", nil)
				active <- err
			}()
			// Read only one byte. The frame has started and its Write cannot complete.
			_ = peer.SetReadDeadline(time.Now().Add(time.Second))
			if _, err := io.ReadFull(peer, make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
			queuedCtx, cancelQueued := context.WithCancel(context.Background())
			defer cancelQueued()
			queued := make(chan error, 1)
			go func() {
				_, err := e.Call(queuedCtx, "queued", nil)
				queued <- err
			}()
			waitForRPCCount(t, e, 2)
			wantActive, wantQueued := error(context.Canceled), error(context.Canceled)
			if replace {
				wantActive, wantQueued = ErrConnectionLost, ErrConnectionLost
			} else {
				cancelQueued()
				requireRPCError(t, queued, wantQueued)
				cancelActive()
			}
			fresh, next := net.Pipe()
			defer fresh.Close()
			defer next.Close()
			if !replace {
				requireRPCError(t, active, wantActive)
			}
			newGen := e.attach(fresh)
			if replace {
				requireRPCError(t, active, wantActive)
				requireRPCError(t, queued, wantQueued)
			}
			e.detach(gen, io.EOF)
			go func() { _ = e.readLoop(fresh, newGen) }()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := e.Call(ctx, "fresh", nil)
				done <- err
			}()
			_ = next.SetDeadline(time.Now().Add(time.Second))
			line, err := bufio.NewReader(next).ReadBytes('\n')
			if err != nil {
				t.Fatal(err)
			}
			req := parseFakeReq(line)
			if req.ID == nil || req.Method != "fresh" {
				t.Fatalf("replacement received unexpected frame %q", line)
			}
			respondFake(next, *req.ID, true)
			requireRPCError(t, done, nil)
			if n := e.pendingCount(); n != 0 {
				t.Fatalf("pending calls after recovery: %d", n)
			}
		})
	}
}

func waitForRPCCount(t *testing.T, e *frameEngine, count int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for e.pendingCount() != count {
		if time.Now().After(deadline) {
			t.Fatalf("expected %d pending calls, got %d", count, e.pendingCount())
		}
		time.Sleep(time.Millisecond)
	}
}

func requireRPCError(t *testing.T, done <-chan error, want error) {
	t.Helper()
	select {
	case err := <-done:
		if !errors.Is(err, want) {
			t.Fatalf("RPC error=%v, want %v", err, want)
		}
	case <-time.After(time.Second):
		t.Fatalf("RPC did not return %v", want)
	}
}
