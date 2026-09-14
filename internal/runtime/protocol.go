// frameEngine：NDJSON JSON-RPC 帧引擎（请求配对 / 事件分发 / hello 握手）。
// 不感知传输——连接由外层挂载（attach）并在断开时卸载（detach）；
// stdio spawn（Runtime）与 TCP dial（TCPClient）共用本层（ADR 0005 双传输同构）。

package runtime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
)

// IPC 帧上限（Go Scanner 与 TS 分行器双侧同限；超限 = 协议错误，断连——
// 不允许静默 EOF 伪装成普通断线，TCP 长连接下会混淆诊断）。
const maxFrameBytes = 1024 * 1024

// ProtocolVersion IPC 协议版本。严格相等校验（兼容性检查，非协商）：
// 不匹配即握手失败，不做降级。ipc.schema.json 顶部声明同一数值。
const ProtocolVersion = 1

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

// RPCError TS 侧错误响应。保留 code 供 errors.As 判定（如 hello 认证失败
// 判 -32001）——禁止解析 Error() 字符串。
type RPCError struct {
	Code    int
	Message string
}

func (e *RPCError) Error() string { return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message) }

// HelloResult hello 响应。hello-ok ≡ 对端就绪（dispatch 可用），即注册完成
// ——TCP 模式不叠加二次就绪等待；runtime.ready 仅保留 stdio 启动语义（ADR 0005）。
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

// helloParams 组装：token 为空则省略——stdio 是同进程树信任，IPC token 是
// 跨节点网络凭证（仅 TCP 形态携带）。
type helloParams struct {
	ProtocolVersion int    `json:"protocolVersion"`
	Token           string `json:"token,omitempty"`
}

// frameEngine 帧引擎。attach/detach 带代数（gen）：迟到的旧连接 detach 不得
// 卸载新连接（stdio autorestart 与 TCP 重连共用该保障）。
type frameEngine struct {
	logger *slog.Logger

	mu       sync.Mutex
	gen      int
	nextID   int
	pending  map[int]chan rpcResponse
	handlers map[string]EventHandler
	// defaultHandler 未被 On 命中的通知帧的兜底分发（tcp 部署态事件桥，
	// 见 Manager.attemptOnce）；nil = 维持丢弃（stdio 形态不设）。
	defaultHandler EventHandler
	writer         io.Writer

	writeMu sync.Mutex // 帧写入串行化（并发 Call 的整行原子性不靠运气）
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

// OnDefault 注册通知帧兜底处理器：方法未被 On 命中时走此分发。
// 事件演进纪律「只增不删」（ipc.schema.json）——新事件方法无需双侧同步
// 注册清单即可达上层，由消费方按 method 自行过滤。
func (e *frameEngine) OnDefault(h EventHandler) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.defaultHandler = h
}

// attach 挂载新连接写端，返回代数（供 detach 校验）。新连接无法应答旧请求：
// 先把全部在途请求以 ErrConnectionLost 失败再切换——因此迟到的旧代 detach
// 无需补清理（代数守卫只保护 writer，不吞掉旧 pending 的失败，review F4）。
func (e *frameEngine) attach(w io.Writer) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	for id, ch := range e.pending {
		ch <- rpcResponse{err: fmt.Errorf("%w: 连接被新连接取代", ErrConnectionLost)}
		close(ch)
		delete(e.pending, id)
	}
	e.gen++
	e.writer = w
	return e.gen
}

// detach 卸载连接：写端置空、在途请求全部以 ErrConnectionLost 失败并清空。
// gen 不匹配（已有更新的连接挂载）时是迟到断线，放弃操作。
func (e *frameEngine) detach(gen int, cause error) {
	e.mu.Lock()
	if gen != e.gen {
		e.mu.Unlock()
		return
	}
	e.writer = nil
	for id, ch := range e.pending {
		ch <- rpcResponse{err: fmt.Errorf("%w: %v", ErrConnectionLost, cause)}
		close(ch)
		delete(e.pending, id)
	}
	e.mu.Unlock()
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
func (e *frameEngine) readLoop(r io.Reader) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxFrameBytes)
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
			// 响应 → 送 pending（含 *RPCError 传播）
			e.mu.Lock()
			ch, ok := e.pending[*raw.ID]
			delete(e.pending, *raw.ID)
			e.mu.Unlock()
			if ok {
				resp := rpcResponse{result: raw.Result}
				if raw.Error != nil {
					resp.err = &RPCError{Code: raw.Error.Code, Message: raw.Error.Message}
				}
				ch <- resp
				close(ch)
			}
			continue
		}
		if raw.Method != nil {
			e.mu.Lock()
			h, ok := e.handlers[*raw.Method]
			fallback := e.defaultHandler
			e.mu.Unlock()
			if ok {
				h(Event{Method: *raw.Method, Params: raw.Params})
			} else if fallback != nil {
				fallback(Event{Method: *raw.Method, Params: raw.Params})
			}
		}
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return fmt.Errorf("%w（>%d bytes）: %v", ErrFrameTooLarge, maxFrameBytes, err)
		}
		return fmt.Errorf("ipc read: %w", err)
	}
	return nil
}

// Call 发请求并等响应。marshal / write / ctx 超时 / 连接断开四条失败路径
// 都清理在途项（连接断开由 detach 批量失败）。
func (e *frameEngine) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	e.mu.Lock()
	if e.writer == nil {
		e.mu.Unlock()
		return nil, ErrNotConnected
	}
	e.nextID++
	id := e.nextID
	ch := make(chan rpcResponse, 1)
	e.pending[id] = ch
	w := e.writer
	e.mu.Unlock()

	req := map[string]any{"id": id, "method": method, "params": params}
	data, err := json.Marshal(req)
	if err != nil {
		e.dropPending(id)
		return nil, fmt.Errorf("marshal req: %w", err)
	}
	e.writeMu.Lock()
	_, werr := w.Write(append(data, '\n'))
	e.writeMu.Unlock()
	if werr != nil {
		e.dropPending(id)
		return nil, fmt.Errorf("write req: %w", werr)
	}

	select {
	case res := <-ch:
		if res.err != nil {
			return nil, res.err
		}
		return res.result, nil
	case <-ctx.Done():
		e.dropPending(id)
		return nil, fmt.Errorf("call %s: %w", method, ctx.Err())
	}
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
// 认证失败 / 版本不匹配经 *RPCError（-32001 / -32002）传播，用 errors.As 判定。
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

// WaitReady 等待 runtime.ready 事件（stdio 启动语义；TCP 模式不依赖、不发）。
func (e *frameEngine) WaitReady(ctx context.Context) error {
	ready := make(chan struct{})
	var once sync.Once
	e.On("runtime.ready", func(evt Event) {
		once.Do(func() { close(ready) })
	})
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("等待 runtime.ready 超时: %w", ctx.Err())
	}
}
