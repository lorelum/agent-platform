// 连接管理器（#88 / ADR 0005）：containerId → handle 的常驻子系统。
//
// 状态机：unregistered → connecting → healthy ⇄ reconnecting；
// 退避到 cap 后持续失败挂 unavailable（展示标签，非终态——仍按 cap 周期
// 持续重试）。权责纪律：manager 只报告通道 snapshot，永不写 Container.status。
//
// 轮换（make-before-break）：Secret watch 触发（仅重置一次退避）→ 用新 token
// 拨第二条连接 hello；成功则由 TS 驱逐旧连接（单活跃所有权），失败（TS 投影
// 文件未同步）则旧连接继续服务、按退避重试。认证拒绝只标 token 缓存失效，
// API 重取频率被退避间隔自然限流。
//
// 在途 RPC 不受保护：连接切换时旧连接上的调用以 ErrConnectionLost 失败，
// 非幂等调用不得盲目重放（ADR 0005 决策 4）。

package workerops

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"
)

// ChannelState 通道状态（仅描述 CP↔runtime IPC 一个维度，不蕴含会话可附着）。
type ChannelState string

const (
	StateUnregistered ChannelState = "unregistered"
	StateConnecting   ChannelState = "connecting"
	StateHealthy      ChannelState = "healthy"
	StateReconnecting ChannelState = "reconnecting"
	StateUnavailable  ChannelState = "unavailable"
)

// 退避与心跳默认值（常量，测试可注入覆盖）。
const (
	backoffBase = 1 * time.Second
	backoffCap  = 30 * time.Second
	// 退避到 cap 后连续失败达到该次数 → 挂 unavailable 标签（仍持续重试）。
	unavailableAfterCapFails = 5
	pingInterval             = 30 * time.Second
	pingTimeout              = 10 * time.Second
	// tokenFetchTimeout GetOrCreate 的 k8s API 调用上限（外部调用有界）。
	tokenFetchTimeout = 15 * time.Second
)

// Snapshot 通道快照（容器详情一等字段；lastErrorClass 为分类枚举，不含载荷）。
// LastHeartbeatAt 指针语义：nil = 从未收到心跳（省略字段）——time.Time 零值
// 会被序列化成 0001-01-01 的伪时间（review #90 F4）。
type Snapshot struct {
	State             ChannelState `json:"state"`
	Transport         string       `json:"transport"`
	RuntimeInstanceID string       `json:"runtimeInstanceId,omitempty"`
	RuntimeVersion    string       `json:"runtimeVersion,omitempty"`
	PodUID            string       `json:"podUID,omitempty"`
	LastHeartbeatAt   *time.Time   `json:"lastHeartbeatAt,omitempty"`
	LastErrorClass    string       `json:"lastErrorClass,omitempty"`
}

// TokenSource 提供（并观察）per-worker IPC token（ADR 0005 决策 4）。
// 实现方为 adapters/kubernetes（集群 Secret 读写，runtime 不 import k8s——本包只定义
// consumer 接口，main 装配）；测试注入 fake。值只经内存，不入 SQLite 不落盘。
type TokenSource interface {
	// GetOrCreate 读回或生成：owned Secret 已存在 → 读回复用（不覆盖——覆盖
	// 等于隐式轮换）；不存在 → crypto/rand 生成并写入。
	GetOrCreate(ctx context.Context, containerID string) (string, error)
	// Watch 注册 token 变化回调（轮换触发）；返回取消函数。
	Watch(containerID string, onChange func()) (cancel func())
	// Delete 撤销 owned Secret（Release 路径；与引用型共享 Secret 保留语义区分）。
	Delete(ctx context.Context, containerID string) error
}

// ErrNoHandle 容器无连接句柄（未注册 / 已注销）。
var ErrNoHandle = errors.New("runtime: 容器未注册")

// handleParams 可注入的循环参数（测试用短值）。
type handleParams struct {
	backoffBase time.Duration
	backoffCap  time.Duration
	pingEvery   time.Duration
	pingTimeout time.Duration
}

func defaultHandleParams() handleParams {
	return handleParams{backoffBase: backoffBase, backoffCap: backoffCap, pingEvery: pingInterval, pingTimeout: pingTimeout}
}

// DialFunc 建立 TCP 客户端（测试注入 fake）。
type DialFunc func(ctx context.Context, logger *slog.Logger, addr string) (*TCPClient, error)

// Manager 连接管理器：containerId → handle；只报告不写状态。
type Manager struct {
	logger *slog.Logger
	tokens TokenSource
	dial   DialFunc
	params handleParams

	mu         sync.Mutex
	handles    map[string]*Handle
	podChanged chan struct{}
}

// NewManager 创建管理器（dial 默认 DialTCP）。
func NewManager(logger *slog.Logger, tokens TokenSource) *Manager {
	return &Manager{
		logger:     logger,
		tokens:     tokens,
		dial:       DialTCP,
		params:     defaultHandleParams(),
		handles:    map[string]*Handle{},
		podChanged: make(chan struct{}),
	}
}

// PodChanges closes when a previously authenticated Pod becomes unreachable or a Pod authenticates.
func (m *Manager) PodChanges() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.podChanged
}

func (m *Manager) notifyPodChange() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.podChanged != nil {
		close(m.podChanged)
	}
	m.podChanged = make(chan struct{})
}

// Attach 登记连接意图：handle 缺失则新建并启动后台连接循环，立即返回，
// 不等待健康。幂等；created 报告本次是否新建。断线重连仍由 handle 循环负责。
func (m *Manager) Attach(containerID, addr string) (created bool) {
	_, created = m.attach(containerID, addr)
	return created
}

// Register 注册容器并阻塞等待一次完整握手（dial + hello；provision 与失败恢复链用，
// 有界由调用方 ctx 保证）。已注册则等待当前连接健康。
func (m *Manager) Register(ctx context.Context, containerID, addr string) error {
	h, _ := m.attach(containerID, addr)
	return h.waitHealthy(ctx)
}

func (m *Manager) attach(containerID, addr string) (*Handle, bool) {
	m.mu.Lock()
	h, ok := m.handles[containerID]
	if !ok {
		h = newHandle(m, containerID, addr)
		m.handles[containerID] = h
	}
	m.mu.Unlock()
	h.start()
	return h, !ok
}

// Unregister 注销：tombstone → cancel（停退避与在途 dial）→ 关连接删 handle。
// 迟到 dial 的成功结果在装回前检查 tombstone，直接丢弃（防复活 handle）。
func (m *Manager) Unregister(ctx context.Context, containerID string) error {
	m.mu.Lock()
	h, ok := m.handles[containerID]
	if ok {
		delete(m.handles, containerID)
	}
	m.mu.Unlock()
	if !ok {
		return nil // 幂等
	}
	h.shutdown()
	return nil
}

// Snapshot 通道快照（不存在 → ok=false）。
func (m *Manager) Snapshot(containerID string) (Snapshot, bool) {
	m.mu.Lock()
	h, ok := m.handles[containerID]
	m.mu.Unlock()
	if !ok {
		return Snapshot{State: StateUnregistered, Transport: "tcp"}, false
	}
	return h.snapshot(), true
}

// Call 经容器路由调用（session 面消费；无句柄 → ErrNoHandle）。
func (m *Manager) Call(ctx context.Context, containerID, method string, params any) (json.RawMessage, error) {
	m.mu.Lock()
	h, ok := m.handles[containerID]
	m.mu.Unlock()
	if !ok {
		return nil, ErrNoHandle
	}
	return h.call(ctx, method, params)
}

// ---------------------------------------------------------------- Handle --

// Handle 一个容器的通道生命周期（后台重连循环 + 当前连接指针）。
type Handle struct {
	m    *Manager
	id   string
	addr string

	mu        sync.Mutex
	started   bool
	tombstone bool
	state     ChannelState
	client    *TCPClient
	snap      Snapshot
	cancel    context.CancelFunc

	consecFails int
	capFails    int // 退避已处于 cap 时的连续失败数（unavailable 判据，#88）
	nextBackoff time.Duration
	tokenCache  string
	tokenDirty  bool
	retryNow    chan struct{} // watch 触发的立即重连信号
	watchCancel func()        // token watch 注销（shutdown 时取消，防泄漏）
}

func newHandle(m *Manager, id, addr string) *Handle {
	return &Handle{
		m:           m,
		id:          id,
		addr:        addr,
		state:       StateConnecting,
		snap:        Snapshot{State: StateConnecting, Transport: "tcp"},
		nextBackoff: m.params.backoffBase,
		retryNow:    make(chan struct{}, 1),
	}
}

func (h *Handle) start() {
	h.mu.Lock()
	if h.started || h.tombstone {
		h.mu.Unlock()
		return
	}
	h.started = true
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	h.mu.Unlock()
	go h.run(ctx)
	// 轮换触发：watch 回调（每次触发 = 一次退避重置 + 立即重连尝试）
	watchCancel := h.m.tokens.Watch(h.id, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.tombstone {
			return
		}
		h.nextBackoff = h.m.params.backoffBase // 仅此路径重置退避（watch 事件一次）
		h.tokenDirty = true
		h.signalRetry()
	})
	h.mu.Lock()
	if h.tombstone {
		h.mu.Unlock()
		watchCancel()
		return
	}
	h.watchCancel = watchCancel
	h.mu.Unlock()
}

func (h *Handle) signalRetry() {
	select {
	case h.retryNow <- struct{}{}:
	default:
	}
}

func (h *Handle) shutdown() {
	h.mu.Lock()
	h.tombstone = true
	cancel := h.cancel
	watchCancel := h.watchCancel
	h.watchCancel = nil
	client := h.client
	h.client = nil
	h.state = StateUnregistered
	h.snap = Snapshot{State: StateUnregistered, Transport: "tcp"}
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if watchCancel != nil {
		watchCancel()
	}
	if client != nil {
		_ = client.Close()
	}
}

// waitHealthy 阻塞直到 healthy 或 ctx 结束。
func (h *Handle) waitHealthy(ctx context.Context) error {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		h.mu.Lock()
		st := h.state
		h.mu.Unlock()
		if st == StateHealthy {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("等待容器 %s 通道就绪: %w", h.id, ctx.Err())
		case <-tick.C:
		}
	}
}

func (h *Handle) snapshot() Snapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.snap
	if s.State == "" {
		s.State = StateUnregistered
	}
	return s
}

func (h *Handle) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	h.mu.Lock()
	c := h.client
	h.mu.Unlock()
	if c == nil {
		return nil, ErrNotConnected
	}
	return c.Call(ctx, method, params)
}

func (h *Handle) setState(st ChannelState, errClass string) {
	h.mu.Lock()
	podDropped := h.state == StateHealthy && st != StateHealthy
	h.state = st
	h.snap.State = st
	if errClass != "" {
		h.snap.LastErrorClass = errClass
	}
	h.mu.Unlock()
	if podDropped {
		h.m.notifyPodChange()
	}
}

// classifyError 归类失败（不含载荷/token——日志与 snapshot 红线）。
func classifyHelloError(err error) string {
	var rpcErr *apperr.RPCError
	if errors.As(err, &rpcErr) {
		switch rpcErr.Code {
		case RPCErrAuthRejected:
			return "auth_rejected"
		case RPCErrVersionMismatch:
			return "version_mismatch"
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "deadline"
	}
	return "dial_refused"
}

// run 单容器通道主循环：拨号 → hello → 服务（ping + 断线监测）→ 退避 → 重试。
func (h *Handle) run(ctx context.Context) {
	for {
		h.mu.Lock()
		if h.tombstone {
			h.mu.Unlock()
			return
		}
		prevState := h.state
		h.mu.Unlock()

		if prevState == StateHealthy {
			h.setState(StateReconnecting, "")
		} else if prevState != StateUnavailable {
			h.setState(StateConnecting, "")
		}

		ok := h.attemptOnce(ctx)
		if !ok {
			if !h.backoffSleep(ctx) {
				return
			}
			continue
		}
		switch h.serve(ctx) {
		case serveStopped:
			return
		case serveDropped:
			// 断线也走基础退避：#92 live 双进程互踢时无间隔乒乓空转
			// （40ms 十连握手）；退避期间 watch 轮换触发可立即唤醒。
			// 断线已确认，先离开 healthy 再睡——快照不得在退避窗口内
			// 继续报告 healthy（R-5 通道状态准确性）。
			h.setState(StateReconnecting, "")
			if !h.backoffSleep(ctx) {
				return
			}
		case serveRotate:
			// watch 轮换：make-before-break 立即重连（不被退避拖慢）
		}
	}
}

// serveResult 健康期服务循环的退出原因（run 循环据此分派重连策略）。
type serveResult int

const (
	serveStopped serveResult = iota // ctx 取消/注销：退出 run
	serveDropped                    // 通道断（ping 失败/远端关闭）：退避后重连
	serveRotate                     // watch 轮换触发：立即重连
)

// attemptOnce 一次拨号 + 握手（含 make-before-break：成功才切换当前连接）。
// ctx 为 handle 生命周期 context（Unregister 取消）——token 获取、拨号与
// 握手全部由它约束，注销可停掉全部在途请求（review #90 F2）。
func (h *Handle) attemptOnce(ctx context.Context) bool {
	h.mu.Lock()
	if h.tokenCache == "" || h.tokenDirty {
		h.mu.Unlock()
		tokCtx, tokCancel := context.WithTimeout(ctx, tokenFetchTimeout)
		tok, err := h.m.tokens.GetOrCreate(tokCtx, h.id)
		tokCancel()
		if err != nil {
			h.m.logger.Error("ipc token 获取失败", "container", h.id, "err", err)
			h.recordFailure("dial_refused")
			return false
		}
		h.mu.Lock()
		h.tokenCache = tok
		h.tokenDirty = false
	}
	tok := h.tokenCache
	h.mu.Unlock()

	helloCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	client, err := h.m.dial(helloCtx, h.m.logger, h.addr)
	if err == nil {
		var hr HelloResult
		hr, err = client.Hello(helloCtx, tok)
		if err == nil {
			cancel()
			// make-before-break：新连接认证成功才接管；旧连接由 TS 驱逐，
			// 此处主动关闭本地旧客户端释放资源
			h.mu.Lock()
			if h.tombstone {
				h.mu.Unlock()
				_ = client.Close() // 迟到成功直接丢弃（防复活）
				return false
			}
			old := h.client
			h.client = client
			podChanged := h.state != StateHealthy || h.snap.PodUID != hr.PodUID
			h.state = StateHealthy
			h.consecFails = 0
			h.capFails = 0
			h.nextBackoff = h.m.params.backoffBase
			hb := time.Now()
			h.snap = Snapshot{
				State:             StateHealthy,
				Transport:         "tcp",
				RuntimeInstanceID: hr.RuntimeInstanceID,
				RuntimeVersion:    hr.RuntimeVersion,
				PodUID:            hr.PodUID,
				LastHeartbeatAt:   &hb,
			}
			h.mu.Unlock()
			if podChanged {
				h.m.notifyPodChange()
			}
			if old != nil {
				_ = old.Close()
			}
			h.m.logger.Info("ipc 通道就绪", "container", h.id, "instance", hr.RuntimeInstanceID)
			return true
		}
		_ = client.Close()
		// 认证拒绝：只标缓存失效（重取频率被退避限流），不重置退避
		if errors.Is(err, context.DeadlineExceeded) {
			// deadline 不代表 token 失效
		} else {
			var rpcErr *apperr.RPCError
			if errors.As(err, &rpcErr) && rpcErr.Code == RPCErrAuthRejected {
				h.mu.Lock()
				h.tokenDirty = true
				h.mu.Unlock()
			}
		}
	}
	cancel()
	h.recordFailure(classifyHelloError(err))
	return false
}

// recordFailure 推进失败统计（review #90 F3）：
//   - 首次失败不翻倍——按当前值（base）等待，首个重试延迟才是 1s 起步语义；
//   - 退避已处于 cap 时不再翻倍，单独累计 capFails，连续 5 次才挂
//     unavailable 标签（仍持续重试，非终态）。
func (h *Handle) recordFailure(errClass string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.consecFails++
	atCap := h.nextBackoff >= h.m.params.backoffCap
	if h.consecFails > 1 && !atCap {
		h.nextBackoff *= 2
		if h.nextBackoff > h.m.params.backoffCap {
			h.nextBackoff = h.m.params.backoffCap
		}
	}
	if atCap {
		h.capFails++
		if h.capFails >= unavailableAfterCapFails {
			h.state = StateUnavailable
			h.snap.State = StateUnavailable
		}
	}
	h.snap.LastErrorClass = errClass
}

// backoffSleep 退避等待（可被 watch 触发的 retryNow 或 ctx 打断）。
func (h *Handle) backoffSleep(ctx context.Context) bool {
	h.mu.Lock()
	d := jitter(h.nextBackoff)
	h.mu.Unlock()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-h.retryNow:
		return true
	case <-t.C:
		return true
	}
}

// jitter ±20%。
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	f := 0.8 + 0.4*rand.Float64()
	return time.Duration(float64(d) * f)
}

// serve 健康期服务：周期 ping + 断线监测；退出原因见 serveResult。
func (h *Handle) serve(ctx context.Context) serveResult {
	tick := time.NewTimer(h.m.params.pingEvery)
	defer tick.Stop()
	for {
		h.mu.Lock()
		client := h.client
		tomb := h.tombstone
		h.mu.Unlock()
		if tomb || client == nil {
			return serveStopped
		}
		pingCtx, cancel := context.WithTimeout(ctx, h.m.params.pingTimeout)
		err := client.Ping(pingCtx)
		cancel()
		if err != nil {
			// 通道断（半开/远端关闭）→ 退避后重连
			return serveDropped
		}
		h.mu.Lock()
		hb := time.Now()
		h.snap.LastHeartbeatAt = &hb
		h.mu.Unlock()
		select {
		case <-ctx.Done():
			return serveStopped
		case <-h.retryNow:
			// watch 触发（轮换）：make-before-break 立即尝试新连接
			return serveRotate
		case <-client.Done():
			return serveDropped
		case <-tick.C:
			tick.Reset(h.m.params.pingEvery)
		}
	}
}

// NewIPCToken 生成 token（TokenSource 实现方复用；hex 32 字节）。
func NewIPCToken() (string, error) {
	var raw [32]byte
	if _, err := crand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate ipc token: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}
