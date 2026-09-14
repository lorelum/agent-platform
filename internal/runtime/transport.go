// Transport 与部署态 TCP 客户端（ADR 0005）。
//
// 帧协议与 stdio 完全同构，仅传输层不同：控制面主动拨号 worker Service
// :4600，首帧 hello 携带 IPC token 完成鉴权与版本兼容性检查。断线重连、
// 退避与通道快照属连接管理器（后续 issue）——TCPClient 是其构建材料，
// 也是本 issue 契约验证的直接对象。

package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
)

// Transport 一条 IPC 通道的建立方式。stdio spawn 由 Runtime 内联实现；
// TCP 经本接口（Dial 语义，控制面是连接发起方）。
type Transport interface {
	Connect(ctx context.Context) (io.ReadWriteCloser, error)
}

// TCPTransport 部署态传输：拨号 worker :4600。鉴权不在传输层（无 TLS，
// 集群内信任域——ADR 0005 accepted risk），在帧协议内（hello 首帧）。
type TCPTransport struct{ Addr string }

// Connect 拨号（遵循 ctx 取消/超时）。
func (t TCPTransport) Connect(ctx context.Context) (io.ReadWriteCloser, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", t.Addr)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", t.Addr, err)
	}
	return conn, nil
}

// TCPClient 部署态单连接客户端：dial → attach → readLoop；断开即终结
// （Done 关闭），不自动重连——重连策略与退避属连接管理器（后续 issue）。
type TCPClient struct {
	engine *frameEngine
	conn   io.ReadWriteCloser
	addr   string
	gen    int
	done   chan struct{}
}

// DialTCP 建立一条 TCP 连接（不做 hello——由调用方显式握手，区分连接失败
// 与认证/版本失败两类错误）。
func DialTCP(ctx context.Context, logger *slog.Logger, addr string) (*TCPClient, error) {
	conn, err := TCPTransport{Addr: addr}.Connect(ctx)
	if err != nil {
		return nil, err
	}
	c := &TCPClient{
		engine: newFrameEngine(logger),
		conn:   conn,
		addr:   addr,
		done:   make(chan struct{}),
	}
	c.gen = c.engine.attach(conn)
	go c.serve()
	return c, nil
}

func (c *TCPClient) serve() {
	err := c.engine.readLoop(c.conn)
	c.engine.detach(c.gen, err)
	// 读循环结束即物理断开：协议错误（帧超限）与正常 EOF 都不留半开连接（review F3）
	_ = c.conn.Close()
	close(c.done)
}

// On 注册事件处理器（TS → Go 通知）。
func (c *TCPClient) On(method string, h EventHandler) { c.engine.On(method, h) }

// OnDefault 注册通知帧兜底处理器（未被 On 命中的方法走此分发）。
func (c *TCPClient) OnDefault(h EventHandler) { c.engine.OnDefault(h) }

// Call 发请求并等响应。
func (c *TCPClient) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return c.engine.Call(ctx, method, params)
}

// Ping 健康检查。
func (c *TCPClient) Ping(ctx context.Context) error { return c.engine.Ping(ctx) }

// Hello 握手（TCP 携带 IPC token；认证/版本失败经 *RPCError 传播）。
func (c *TCPClient) Hello(ctx context.Context, token string) (HelloResult, error) {
	return c.engine.Hello(ctx, token)
}

// Done 连接断开信号（readLoop 结束）。
func (c *TCPClient) Done() <-chan struct{} { return c.done }

// Addr 拨号地址（诊断用）。
func (c *TCPClient) Addr() string { return c.addr }

// Close 主动关闭连接（幂等：重复 Close 由底层语义吸收）。
func (c *TCPClient) Close() error { return c.conn.Close() }
