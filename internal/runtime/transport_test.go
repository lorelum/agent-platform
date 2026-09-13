package runtime

// TCP 传输与 hello 握手测试（#87 验收：五路径 + pending 清理 + 帧超限 +
// RPCError typed + UnavailableClient）。fakeTS 在进程内模拟 TS 会话面行为。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

func TestTCPHelloSuccess(t *testing.T) {
	events := make(chan Event, 4)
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
			writeFakeFrame(conn, map[string]any{"method": "session.started", "params": map[string]any{"sessionId": "s1"}})
		}
		return true
	})
	c, err := DialTCP(context.Background(), testLogger(), addr)
	if err != nil {
		t.Fatalf("DialTCP: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	c.On("session.started", func(evt Event) { events <- evt })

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
	select {
	case evt := <-events:
		if evt.Method != "session.started" {
			t.Errorf("事件 method = %q", evt.Method)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("未收到事件推送")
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
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != RPCErrAuthRejected {
		t.Fatalf("期望 *RPCError{code:%d}（errors.As 判定，不解析字符串），得到 %v", RPCErrAuthRejected, err)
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
		var rpcErr *RPCError
		if !errors.As(err, &rpcErr) || rpcErr.Code != RPCErrVersionMismatch {
			t.Fatalf("期望 RPCError -32002，得到 %v", err)
		}
	})
	t.Run("strict_result_check", func(t *testing.T) {
		addr, _ := startFakeTS(t, func(conn net.Conn, line []byte) bool {
			req := parseFakeReq(line)
			if req.Method == "hello" {
				respondFake(conn, *req.ID, map[string]any{"ok": true, "protocolVersion": 2})
				return true
			}
			return true
		})
		c, err := DialTCP(context.Background(), testLogger(), addr)
		if err != nil {
			t.Fatalf("DialTCP: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		if _, err := c.Hello(context.Background(), "tok"); !errors.Is(err, ErrVersionMismatch) {
			t.Fatalf("对端 protocolVersion=2 应严格校验失败（非协商），得到 %v", err)
		}
	})
}

func TestTCPHelloDeadline(t *testing.T) {
	addr, _ := startFakeTS(t, func(conn net.Conn, line []byte) bool {
		time.Sleep(2 * time.Second) // 永不响应
		return true
	})
	c, err := DialTCP(context.Background(), testLogger(), addr)
	if err != nil {
		t.Fatalf("DialTCP: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := c.Hello(ctx, "tok"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("静默对端应超时，得到 %v", err)
	}
	if n := c.engine.pendingCount(); n != 0 {
		t.Errorf("超时路径 pending 泄漏: %d", n)
	}
}

func TestTCPNonHelloFirstFrameRejected(t *testing.T) {
	addr, _ := startFakeTS(t, func(conn net.Conn, line []byte) bool {
		req := parseFakeReq(line)
		if req.Method != "hello" {
			return false // TS 侧纪律：未认证非 hello 即断
		}
		respondFake(conn, *req.ID, map[string]any{"ok": true, "protocolVersion": ProtocolVersion})
		return true
	})
	c, err := DialTCP(context.Background(), testLogger(), addr)
	if err != nil {
		t.Fatalf("DialTCP: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// 跳过 hello 直接发业务帧 → 对端断开 → 在途 Call 以 ErrConnectionLost 失败
	_, err = c.Call(ctx, "ping", map[string]any{})
	if !errors.Is(err, ErrConnectionLost) {
		t.Fatalf("未认证先发他法：期望 ErrConnectionLost，得到 %v", err)
	}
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
				big := bytes.Repeat([]byte("a"), maxFrameBytes+1024)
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
		big := bytes.Repeat([]byte("a"), maxFrameBytes+10)
		_, _ = w.Write(append(big, '\n'))
		_ = w.Close()
	}()
	if err := e.readLoop(r); !errors.Is(err, ErrFrameTooLarge) {
		t.Errorf("期望 ErrFrameTooLarge（显式协议错误，非静默 EOF），得到 %v", err)
	}
}

func TestCallPendingCleanupPaths(t *testing.T) {
	e := newFrameEngine(testLogger())
	e.attach(io.Discard)

	// marshal 失败路径
	if _, err := e.Call(context.Background(), "x", make(chan int)); err == nil {
		t.Fatal("不可序列化参数应报错")
	}
	// ctx 超时路径
	tctx, tcancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer tcancel()
	if _, err := e.Call(tctx, "never", map[string]any{}); err == nil {
		t.Fatal("超时应报错")
	}
	if n := e.pendingCount(); n != 0 {
		t.Errorf("marshal/超时路径 pending 泄漏: %d", n)
	}

	// write 失败路径
	e2 := newFrameEngine(testLogger())
	e2.attach(errWriter{})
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
	go func() { _ = e.readLoop(silentR) }()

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
	g1 := e.attach(io.Discard)
	g2 := e.attach(io.Discard)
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
	e3.attach(drainW)
	silentR, _ := io.Pipe()
	go func() { _ = e3.readLoop(silentR) }()
	errCh := make(chan error, 1)
	go func() {
		_, err := e3.Call(context.Background(), "ping", nil) // 无人响应 → 在途
		errCh <- err
	}()
	time.Sleep(100 * time.Millisecond)
	e3.attach(io.Discard) // 新连接接管 → 旧在途立即失败
	select {
	case err := <-errCh:
		if !errors.Is(err, ErrConnectionLost) {
			t.Errorf("attach 应失败旧代在途请求（ErrConnectionLost），得到 %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("attach 新连接未失败旧代在途请求")
	}
}

func TestUnavailableClient(t *testing.T) {
	var c UnavailableClient
	c.On("x", func(Event) {}) // no-op，不 panic
	if _, err := c.Call(context.Background(), "ping", nil); !errors.Is(err, ErrChannelUnavailable) {
		t.Fatalf("UnavailableClient.Call 应返回 ErrChannelUnavailable: %v", err)
	}
}
