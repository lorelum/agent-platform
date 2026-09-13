// Package runtime 管理 TS 会话面连接（agent-runtime）。
//
// ADR 0001 / #39 / ADR 0005：帧协议为 NDJSON JSON-RPC（ipc/ipc.schema.json），
// 传输双形态同构——dev = 本地 spawn（stdio），部署 = TCP（控制面拨号
// worker :4600，首帧 hello 鉴权）。分层：
//   - frameEngine（protocol.go）：帧引擎，不感知传输；
//   - Runtime（本文件）：stdio 策略——spawn + 崩溃 autorestart + hello 检查；
//   - TCPClient（transport.go）：部署态单连接客户端。
//
// 连接管理器（containerId → handle、退避重连、通道快照）属后续 issue。
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"time"
)

// helloTimeout stdio spawn 后 hello 兼容性检查的时限。
const helloTimeout = 5 * time.Second

// Runtime 开发态 TS 会话面（stdio）：spawn 子进程，崩溃自动重启（带 backoff）。
type Runtime struct {
	engine *frameEngine
	logger *slog.Logger

	mu     sync.Mutex
	cmd    *exec.Cmd
	exitCh chan struct{} // 每轮 spawn 的退出信号（supervisor 等它）

	stopOnce sync.Once
	stopCh   chan struct{}
}

// New 创建 stdio Runtime（不启动）。
func New(logger *slog.Logger) *Runtime {
	return &Runtime{
		engine: newFrameEngine(logger),
		logger: logger,
		stopCh: make(chan struct{}),
	}
}

// On 注册事件处理器（TS → Go 通知；跨重启保留）。
func (r *Runtime) On(method string, h EventHandler) { r.engine.On(method, h) }

// Call 发请求（Go → TS），等响应（带超时）。
func (r *Runtime) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return r.engine.Call(ctx, method, params)
}

// Ping 健康检查（带超时）。
func (r *Runtime) Ping(ctx context.Context) error { return r.engine.Ping(ctx) }

// Hello stdio 握手（免 token——同进程树信任，ADR 0005）。
func (r *Runtime) Hello(ctx context.Context) (HelloResult, error) { return r.engine.Hello(ctx, "") }

// WaitReady 等待 runtime.ready 事件（stdio 启动握手）。
func (r *Runtime) WaitReady(ctx context.Context) error { return r.engine.WaitReady(ctx) }

// Start 启动 supervisor 循环：spawn 子进程，崩溃自动重启（带 backoff），
// Stop() 或 ctx 取消则退出。每轮 spawn 后做 hello 兼容性检查（失败按进程
// 崩溃处理——版本不匹配的会话面不可用必须可见，不静默降级）。
func (r *Runtime) Start(ctx context.Context, nodePath, entry string, cwd string) error {
	go r.supervise(ctx, nodePath, entry, cwd)
	return nil
}

// supervise 循环 spawn（崩溃 autorestart，带 500ms backoff）。
func (r *Runtime) supervise(ctx context.Context, nodePath, entry, cwd string) {
	const backoff = 500 * time.Millisecond
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.stopCh:
			return
		default:
		}

		restarted, err := r.spawnOnce(ctx, nodePath, entry, cwd)
		if err != nil {
			r.logger.Error("agent-runtime spawn 失败", "err", err)
			return
		}
		if restarted {
			r.logger.Info("agent-runtime 崩溃，已自动重启")
		}

		// 等进程退出（spawnOnce 内部 Wait 后 close(exitCh)）；
		// 在途请求由 readLoop 的 detach 批量失败（ErrConnectionLost）
		select {
		case <-r.exitCh:
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return
			case <-r.stopCh:
				return
			}
		case <-ctx.Done():
			return
		case <-r.stopCh:
			return
		}
	}
}

// spawnOnce spawn 一次子进程并挂载帧引擎；hello 检查失败 kill 进程（supervisor
// 经 exitCh 走退避重启路径）。返回是否是新 spawn（相对上次）。
func (r *Runtime) spawnOnce(ctx context.Context, nodePath, entry, cwd string) (bool, error) {
	cmd := exec.CommandContext(ctx, nodePath, entry)
	cmd.Dir = cwd

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return false, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, fmt.Errorf("stdout pipe: %w", err)
	}
	cmd.Stderr = os.Stderr // TS 日志透传到主进程 stderr（便于排查）

	if err := cmd.Start(); err != nil {
		return false, fmt.Errorf("spawn: %w", err)
	}

	r.mu.Lock()
	r.cmd = cmd
	// 每轮新 exitCh（旧的已 close）
	r.exitCh = make(chan struct{})
	exitCh := r.exitCh
	r.mu.Unlock()

	// 挂载新连接；读 stdout（响应 + 事件），EOF/错误即 detach（清在途、置空写端）
	gen := r.engine.attach(stdin)
	go func() {
		err := r.engine.readLoop(stdout)
		r.engine.detach(gen, err)
		if err != nil {
			// 协议错误（帧超限 / IO 错）下子进程可能仍存活：终止它，让 supervisor
			// 观察到退出并走退避重启，而不是留下「不再读帧」的僵死通道（review F3）
			r.mu.Lock()
			cmd := r.cmd
			r.mu.Unlock()
			if cmd != nil && cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		}
	}()

	// 进程退出 → 通知 supervisor
	go func() {
		_ = cmd.Wait()
		close(exitCh)
	}()

	// hello 兼容性检查（恒发、免 token）：失败 kill，按崩溃重启路径重试
	helloCtx, cancel := context.WithTimeout(ctx, helloTimeout)
	defer cancel()
	if _, err := r.Hello(helloCtx); err != nil {
		r.logger.Error("agent-runtime hello 失败（版本不兼容或启动异常）", "err", err)
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
	return true, nil
}

// Stop 停止子进程。
func (r *Runtime) Stop() {
	r.stopOnce.Do(func() {
		close(r.stopCh)
		r.mu.Lock()
		cmd := r.cmd
		r.mu.Unlock()
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
}

// ErrChannelUnavailable 会话通道不可用：tcp 传输形态下连接管理器（后续 issue）
// 未接入前的显式失败。
var ErrChannelUnavailable = errors.New("runtime: 会话通道不可用（tcp 形态连接管理器未接入）")

// UnavailableClient 显式失败的会话面客户端。tcp 传输在连接管理器接入前的
// main 装配占位——禁止 noop 制造虚假可用（与 lifecycle 的
// NewUnavailableRuntimeRegistrar 同一纪律，#87）。
type UnavailableClient struct{}

// Call 恒失败（显式 signalling，不静默）。
func (UnavailableClient) Call(context.Context, string, any) (json.RawMessage, error) {
	return nil, ErrChannelUnavailable
}

// On 事件注册 no-op（无连接，无事件）。
func (UnavailableClient) On(string, EventHandler) {}
