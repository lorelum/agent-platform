// NDJSON JSON-RPC frame engine for authenticated worker TCP connections.

package workerops

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

// IPC 帧上限（Go Scanner 与 TS 分行器双侧同限；超限 = 协议错误，断连——
// 不允许静默 EOF 伪装成普通断线，TCP 长连接下会混淆诊断）。
const MaxFrameBytes = 4 * 1024 * 1024

// ProtocolVersion IPC 协议版本。严格相等校验（兼容性检查，非协商）：
// 不匹配即握手失败，不做降级。ipc.schema.json 顶部声明同一数值。
const ProtocolVersion = 4

// JSON-RPC 错误码（契约内约定；-32601/-32000 为既有语义）。
const (
	RPCErrAuthRejected    = -32001 // hello 认证失败
	RPCErrVersionMismatch = -32002 // protocolVersion 不匹配
)

var (
	// ErrNotConnected 无挂载连接（未启动 / 已断开 / 已卸载）。
	ErrNotConnected = errors.New("runtime: 无可用连接")
	// ErrConnectionLost 连接断开（在途请求以此失败，不得静默返回空成功）。
	ErrConnectionLost = errors.New("runtime: 连接断开")
	// ErrFrameTooLarge 帧超限（协议错误）。
	ErrFrameTooLarge = errors.New("runtime: IPC 帧超限")
	// ErrVersionMismatch protocolVersion 严格校验失败。
	ErrVersionMismatch = errors.New("runtime: IPC protocolVersion 不匹配")
)

// HelloResult hello 响应。hello-ok ≡ 对端就绪（dispatch 可用），即注册完成
type HelloResult struct {
	OK                bool   `json:"ok"`
	ProtocolVersion   int    `json:"protocolVersion"`
	RuntimeInstanceID string `json:"runtimeInstanceId"`
	RuntimeVersion    string `json:"runtimeVersion"`
	PodUID            string `json:"podUID,omitempty"`
}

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

// helloParams carries the worker's IPC authentication token.
type helloParams struct {
	ProtocolVersion int    `json:"protocolVersion"`
	Token           string `json:"token,omitempty"`
}

const frameWriteTimeout = 30 * time.Second

type frameConnection struct {
	writer io.WriteCloser
	gen    int
	write  chan struct{} // a single write slot, acquired with context cancellation
}

// frameEngine 帧引擎。attach/detach 带代数（gen）：迟到的旧连接 detach 不得
// 卸载新连接。
type frameEngine struct {
	logger *slog.Logger

	mu       sync.Mutex
	gen      int
	nextID   int
	pending  map[int]chan rpcResponse
	handlers map[string]EventHandler
	conn     *frameConnection
}

func newFrameEngine(logger *slog.Logger) *frameEngine {
	return &frameEngine{
		logger:   logger,
		pending:  map[int]chan rpcResponse{},
		handlers: map[string]EventHandler{},
	}
}

// On 注册事件处理器（TS → Go 通知；跨重连保留）。
func (e *frameEngine) On(method string, h EventHandler) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.handlers[method] = h
}

// attach 挂载新连接写端，返回代数（供 detach 校验）。新连接无法应答旧请求：
// 先把全部在途请求以 ErrConnectionLost 失败再切换——因此迟到的旧代 detach
// 无需补清理（代数守卫只保护 writer，不吞掉旧 pending 的失败，review F4）。
func (e *frameEngine) attach(w io.WriteCloser) int {
	e.mu.Lock()
	old := e.conn
	for id, ch := range e.pending {
		ch <- rpcResponse{err: fmt.Errorf("%w: 连接被新连接取代", ErrConnectionLost)}
		close(ch)
		delete(e.pending, id)
	}
	e.gen++
	gen := e.gen
	e.conn = &frameConnection{writer: w, gen: gen, write: make(chan struct{}, 1)}
	e.mu.Unlock()
	if old != nil {
		_ = old.writer.Close()
	}
	return gen
}

// detach 卸载连接：写端置空、在途请求全部以 ErrConnectionLost 失败并清空。
// gen 不匹配（已有更新的连接挂载）时是迟到断线，放弃操作。
func (e *frameEngine) detach(gen int, cause error) {
	e.mu.Lock()
	if e.conn == nil || gen != e.conn.gen {
		e.mu.Unlock()
		return
	}
	old := e.conn
	e.conn = nil
	for id, ch := range e.pending {
		ch <- rpcResponse{err: fmt.Errorf("%w: %v", ErrConnectionLost, cause)}
		close(ch)
		delete(e.pending, id)
	}
	e.mu.Unlock()
	_ = old.writer.Close()
	if cause == nil {
		cause = io.EOF
	}
	if e.logger != nil {
		e.logger.Debug("ipc 连接卸载", "cause", cause)
	}
}

// dropPending 删除单条在途请求（marshal / write / ctx 超时路径——防泄漏）。
func (e *frameEngine) dropPending(id int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.pending, id)
}

// pendingCount 在途请求数（测试用：断言无泄漏）。
func (e *frameEngine) pendingCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.pending)
}

// readLoop 读连接 NDJSON：响应（有 id）送 pending，事件（无 id 有 method）送
// handler。返回错误 = 异常断开（含帧超限）；nil = 对端正常关闭（EOF）。
func (e *frameEngine) readLoop(r io.Reader, gen int) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), MaxFrameBytes)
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
			// 响应 → 送 pending（含 *apperr.RPCError 传播）
			e.mu.Lock()
			if e.conn == nil || e.conn.gen != gen {
				e.mu.Unlock()
				return nil
			}
			ch, ok := e.pending[*raw.ID]
			delete(e.pending, *raw.ID)
			e.mu.Unlock()
			if ok {
				resp := rpcResponse{result: raw.Result}
				if raw.Error != nil {
					resp.err = &apperr.RPCError{Code: raw.Error.Code, Message: raw.Error.Message}
				}
				ch <- resp
				close(ch)
			}
			continue
		}
		if raw.Method != nil {
			e.mu.Lock()
			if e.conn == nil || e.conn.gen != gen {
				e.mu.Unlock()
				return nil
			}
			h, ok := e.handlers[*raw.Method]
			e.mu.Unlock()
			if ok {
				h(Event{Method: *raw.Method, Params: raw.Params})

			}
		}
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return fmt.Errorf("%w（>%d bytes）: %v", ErrFrameTooLarge, MaxFrameBytes, err)
		}
		return fmt.Errorf("ipc read: %w", err)
	}
	return nil
}

// Call 发请求并等响应。marshal / write / ctx 超时 / 连接断开四条失败路径
// 都清理在途项（连接断开由 detach 批量失败）。
func (e *frameEngine) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	e.mu.Lock()
	if e.conn == nil {
		e.mu.Unlock()
		return nil, ErrNotConnected
	}
	if err := ctx.Err(); err != nil {
		e.mu.Unlock()
		return nil, fmt.Errorf("call %s: %w", method, err)
	}
	e.nextID++
	id := e.nextID
	ch := make(chan rpcResponse, 1)
	e.pending[id] = ch
	conn := e.conn
	e.mu.Unlock()
	defer e.dropPending(id)

	req := map[string]any{"id": id, "method": method, "params": params}
	data, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal req: %w", err)
	}
	select {
	case conn.write <- struct{}{}:
	case res := <-ch:
		return res.result, res.err
	case <-ctx.Done():
		return nil, fmt.Errorf("call %s: %w", method, ctx.Err())
	}
	werr := e.writeFrame(ctx, conn, append(data, '\n'))
	<-conn.write
	if werr != nil {
		return nil, werr
	}

	select {
	case res := <-ch:
		return res.result, res.err
	case <-ctx.Done():
		return nil, fmt.Errorf("call %s: %w", method, ctx.Err())
	}
}

func (e *frameEngine) writeFrame(ctx context.Context, conn *frameConnection, data []byte) error {
	e.mu.Lock()
	current := e.conn == conn
	e.mu.Unlock()
	if !current {
		return ErrConnectionLost
	}
	writeCtx, cancel := context.WithTimeout(ctx, frameWriteTimeout)
	defer cancel()
	if err := writeCtx.Err(); err != nil {
		return fmt.Errorf("write req: %w", err)
	}
	// A cancelled write may have emitted part of a frame. Close this generation
	// to unblock Write and prevent any queued frame from using the same stream.
	stop := context.AfterFunc(writeCtx, func() { e.detach(conn.gen, writeCtx.Err()) })
	_, err := conn.writer.Write(data)
	stopped := stop()
	if cause := writeCtx.Err(); cause != nil {
		if !stopped || err != nil {
			e.detach(conn.gen, cause)
		}
		return fmt.Errorf("write req: %w", cause)
	}
	if err != nil {
		e.detach(conn.gen, err)
		return fmt.Errorf("write req: %w: %w", ErrConnectionLost, err)
	}
	return nil
}

// Ping 健康检查。
func (e *frameEngine) Ping(ctx context.Context) error {
	res, err := e.Call(ctx, "ping", map[string]any{})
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

// Hello 握手（兼容性检查）：protocolVersion 严格相等；hello-ok 即对端就绪。
// 认证失败 / 版本不匹配经 *apperr.RPCError（-32001 / -32002）传播，用 errors.As 判定。
func (e *frameEngine) Hello(ctx context.Context, token string) (HelloResult, error) {
	res, err := e.Call(ctx, "hello", helloParams{ProtocolVersion: ProtocolVersion, Token: token})
	if err != nil {
		return HelloResult{}, err
	}
	var hr HelloResult
	if err := json.Unmarshal(res, &hr); err != nil {
		return hr, fmt.Errorf("unmarshal hello: %w", err)
	}
	if !hr.OK || hr.ProtocolVersion != ProtocolVersion {
		return hr, fmt.Errorf("%w: 对端 protocolVersion=%d（本地 %d）", ErrVersionMismatch, hr.ProtocolVersion, ProtocolVersion)
	}
	return hr, nil
}
