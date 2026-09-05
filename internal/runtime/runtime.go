// Package runtime 管理 TS 会话面子进程（agent-runtime）。
//
// ADR 0001 / #39：Go 编排面 spawn node 子进程（每 worker 一个），经 NDJSON
// stdio JSON-RPC 通信（ipc/ipc.schema.json）。负责：spawn、健康检查（ping）、
// 崩溃检测 + autorestart、发指令（session/*）、收事件（session.*/runtime.*）。
package runtime

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"time"
)

// rpcResponse 一次调用的响应（含 error 传播）。
type rpcResponse struct {
	result json.RawMessage
	err    error
}

// Event TS → Go 事件（无 id 通知）。
type Event struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// EventHandler 收到 TS 事件的回调。
type EventHandler func(evt Event)

// Runtime 一个 TS 会话面实例（一个 agent-runtime 子进程）。
type Runtime struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	exitCh   chan struct{} // 每轮 spawn 的退出信号（supervisor 等它）
	handlers map[string]EventHandler
	logger   *slog.Logger

	mu       sync.Mutex
	nextID   int
	pending  map[int]chan rpcResponse // 请求 id → 响应通道
	stopOnce sync.Once
	stopCh   chan struct{}
}

// New 创建 Runtime（不启动）。
func New(logger *slog.Logger) *Runtime {
	return &Runtime{
		logger:   logger,
		handlers: map[string]EventHandler{},
		pending:  map[int]chan rpcResponse{},
		stopCh:   make(chan struct{}),
	}
}

// On 注册事件处理器（TS → Go 通知）。
func (r *Runtime) On(method string, h EventHandler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.handlers[method] = h
}

// Start 启动 supervisor 循环：spawn 子进程，崩溃自动重启（带 backoff），
// Stop() 或 ctx 取消则退出。每轮 spawn 后发 runtime.ready（WaitReady 等它）。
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

		// 等进程退出（spawnOnce 内部 Wait 后 close(exitCh)）
		select {
		case <-r.exitCh:
			// 崩溃/退出 → 清理 pending → backoff 后重 spawn
			r.clearPending()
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

// spawnOnce spawn 一次子进程，返回是否是新 spawn（相对上次）。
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
	r.stdin = stdin
	// 每轮新 exitCh（旧的已 close）
	r.exitCh = make(chan struct{})
	exitCh := r.exitCh
	// pending 需跨 spawn 保留?——不：新进程不认识旧请求，清掉
	r.clearPendingLocked()
	r.mu.Unlock()

	// 读 stdout NDJSON（事件 + 响应）
	go r.readLoop(stdout)

	// 进程退出 → 通知 supervisor
	go func() {
		_ = cmd.Wait()
		close(exitCh)
	}()

	return true, nil
}

// clearPending 关闭并清空 pending（进程重启后旧请求作废）。
func (r *Runtime) clearPending() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearPendingLocked()
}

func (r *Runtime) clearPendingLocked() {
	for id, ch := range r.pending {
		close(ch)
		delete(r.pending, id)
	}
}

// readLoop 读 stdout NDJSON：区分响应（有 id）与事件（无 id）。
func (r *Runtime) readLoop(stdout io.Reader) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024) // 帧上限 1MB
	for scanner.Scan() {
		line := scanner.Bytes()
		var raw struct {
			ID     *int            `json:"id"`
			Method *string         `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(line, &raw); err != nil {
			continue // 坏行跳过（不污染）
		}
		if raw.ID != nil {
			// 响应 → 送 pending（含 error）
			r.mu.Lock()
			ch, ok := r.pending[*raw.ID]
			delete(r.pending, *raw.ID)
			r.mu.Unlock()
			if ok {
				resp := rpcResponse{result: raw.Result}
				if raw.Error != nil {
					resp.err = fmt.Errorf("rpc error %d: %s", raw.Error.Code, raw.Error.Message)
				}
				ch <- resp
				close(ch)
			}
			continue
		}
		if raw.Method != nil {
			// 事件 → 分发 handler
			r.mu.Lock()
			h, ok := r.handlers[*raw.Method]
			r.mu.Unlock()
			if ok {
				h(Event{Method: *raw.Method, Params: raw.Params})
			}
		}
	}
}

// Call 发请求（Go → TS），等响应（带超时）。
func (r *Runtime) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	r.mu.Lock()
	r.nextID++
	id := r.nextID
	ch := make(chan rpcResponse, 1)
	r.pending[id] = ch
	r.mu.Unlock()

	req := map[string]any{"id": id, "method": method, "params": params}
	data, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal req: %w", err)
	}
	if _, err := r.stdin.Write(append(data, '\n')); err != nil {
		return nil, fmt.Errorf("write req: %w", err)
	}

	select {
	case res := <-ch:
		if res.err != nil {
			return nil, res.err
		}
		return res.result, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("call %s: %w", method, ctx.Err())
	}
}

// Ping 健康检查（带超时）。
func (r *Runtime) Ping(ctx context.Context) error {
	res, err := r.Call(ctx, "ping", map[string]any{})
	if err != nil {
		return err
	}
	var pong struct {
		Pong    bool   `json:"pong"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(res, &pong); err != nil {
		return fmt.Errorf("unmarshal pong: %w", err)
	}
	if !pong.Pong {
		return fmt.Errorf("ping 返回非 pong")
	}
	return nil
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

// WaitReady 等待 runtime.ready 事件（启动握手）。
func (r *Runtime) WaitReady(ctx context.Context) error {
	ready := make(chan struct{})
	var once sync.Once
	r.On("runtime.ready", func(evt Event) {
		once.Do(func() { close(ready) })
	})
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("等待 runtime.ready 超时: %w", ctx.Err())
	}
}
