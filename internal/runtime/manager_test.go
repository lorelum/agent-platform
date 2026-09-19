package runtime

// 连接管理器测试（#88 验收）：注册→healthy→Call 路由、断线重连、退避封顶后
// unavailable 标签仍持续重试（不停试）、make-before-break 轮换（旧凭据失效
// 时刻 = 新握手成功）、watch 单次重置退避、auth 拒绝只标脏、Unregister
// tombstone 不复活。fakeTS（transport_test.go）承担 TS 侧协议行为。

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// tokenFake 可轮换 token 源：计数 + 时间戳（退避时序断言）+ watch 触发语义。
type tokenFake struct {
	mu           sync.Mutex
	token        string
	getOrCreates int
	timestamps   []time.Time
	watchActive  func()
	watchCancels int
}

// setTestParams 注入循环参数（测试专用；原 Manager.SetParams 的半导出
// setter 已随清理移到测试侧——同包直写未导出字段）。
func setTestParams(m *Manager, p handleParams) { m.params = p }

// setTestDialFunc 注入拨号实现（测试专用，同上）。
func setTestDialFunc(m *Manager, f DialFunc) { m.dial = f }

func (f *tokenFake) GetOrCreate(_ context.Context, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getOrCreates++
	f.timestamps = append(f.timestamps, time.Now())
	return f.token, nil
}

// stamps 取每次 GetOrCreate（≈每次拨号尝试）的时间戳副本。
func (f *tokenFake) stamps() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Time(nil), f.timestamps...)
}

func (f *tokenFake) Get(_ context.Context, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.token, nil
}

func (f *tokenFake) Delete(_ context.Context, _ string) error { return nil }

func (f *tokenFake) Watch(_ string, onChange func()) (cancel func()) {
	f.mu.Lock()
	f.watchActive = onChange
	f.mu.Unlock()
	return func() {
		f.mu.Lock()
		f.watchCancels++
		f.mu.Unlock()
	}
}

func (f *tokenFake) setToken(tok string) {
	f.mu.Lock()
	f.token = tok
	f.mu.Unlock()
}

func (f *tokenFake) trigger() { // 模拟 Secret watch 事件（轮换）
	f.mu.Lock()
	cb := f.watchActive
	f.mu.Unlock()
	if cb != nil {
		cb()
	}
}

func (f *tokenFake) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.getOrCreates, f.watchCancels
}

// tokenTS token 校验型 fakeTS：hello 携带当前 token 才放行；旧连接不经
// hello、继续应答 ping（旧凭据失效时刻 = 新握手成功瞬间——TS 侧驱逐语义
// 之外的「旧连接持续服务」由 MBB 保证）。返回 handler 与 token 切换函数。
func tokenTS(hellos, pings *atomic.Int64) (func(net.Conn, []byte) bool, func(string)) {
	var mu sync.Mutex
	current := "tok-1"
	return func(conn net.Conn, line []byte) bool {
			req := parseFakeReq(line)
			switch req.Method {
			case "hello":
				var p struct {
					Token           string `json:"token"`
					ProtocolVersion int    `json:"protocolVersion"`
				}
				_ = json.Unmarshal(req.Params, &p)
				mu.Lock()
				want := current
				mu.Unlock()
				if p.Token != want || p.ProtocolVersion != ProtocolVersion {
					respondFakeErr(conn, *req.ID, RPCErrAuthRejected, "token mismatch")
					return false // 拒绝即断（fail-closed）
				}
				hellos.Add(1)
				respondFake(conn, *req.ID, map[string]any{
					"ok": true, "protocolVersion": ProtocolVersion,
					"runtimeInstanceId": "ri-" + want, "runtimeVersion": "t", "podUID": "pod-1",
				})
				return true
			case "ping":
				pings.Add(1)
				respondFake(conn, *req.ID, map[string]any{"pong": true})
				return true
			}
			return true
		}, func(tok string) {
			mu.Lock()
			current = tok
			mu.Unlock()
		}
}

func fastManager(t *testing.T, tok *tokenFake) *Manager {
	t.Helper()
	m := NewManager(testLogger(), tok)
	setTestParams(m, handleParams{backoffBase: 5 * time.Millisecond, backoffCap: 40 * time.Millisecond, pingEvery: 20 * time.Millisecond, pingTimeout: 500 * time.Millisecond})
	return m
}

// waitState 轮询等待快照状态到位。
func waitState(t *testing.T, m *Manager, id string, want ChannelState, timeout time.Duration) Snapshot {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if snap, ok := m.Snapshot(id); ok && snap.State == want {
			return snap
		}
		time.Sleep(5 * time.Millisecond)
	}
	snap, _ := m.Snapshot(id)
	t.Fatalf("等待状态 %s 超时（当前 %+v）", want, snap)
	return snap
}

// TestManagerHealthyLifecycle 注册→healthy→Call 路由→注销（物理断开 + watch
// 取消 + handle 删除 + ErrNoHandle）。
func TestManagerHealthyLifecycle(t *testing.T) {
	var hellos, pings atomic.Int64
	handler, _ := tokenTS(&hellos, &pings)
	addr, peerEOF := startFakeTS(t, handler)
	tok := &tokenFake{token: "tok-1"}
	m := fastManager(t, tok)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := m.Register(ctx, "ctr-1", addr); err != nil {
		t.Fatalf("Register: %v", err)
	}
	snap := waitState(t, m, "ctr-1", StateHealthy, time.Second)
	if snap.RuntimeInstanceID != "ri-tok-1" || snap.Transport != "tcp" {
		t.Fatalf("snapshot 不符: %+v", snap)
	}

	// Call 经容器路由
	var res struct {
		Pong bool `json:"pong"`
	}
	raw, err := m.Call(ctx, "ctr-1", "ping", nil)
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if err := json.Unmarshal(raw, &res); err != nil || !res.Pong {
		t.Fatalf("ping 结果不符: %s err=%v", raw, err)
	}

	if err := m.Unregister(ctx, "ctr-1"); err != nil {
		t.Fatalf("Unregister: %v", err)
	}
	select {
	case <-peerEOF: // 物理断开（F3 纪律）
	case <-time.After(time.Second):
		t.Fatal("注销后未见物理断开")
	}
	if _, ok := m.Snapshot("ctr-1"); ok {
		t.Fatal("注销后 handle 仍在 map（应删除）")
	}
	if _, err := m.Call(ctx, "ctr-1", "ping", nil); err != ErrNoHandle {
		t.Fatalf("注销后 Call 应 ErrNoHandle，得到 %v", err)
	}
	_, watchCancels := tok.counts()
	if watchCancels == 0 {
		t.Fatal("注销未取消 token watch（泄漏）")
	}
}

// TestManagerReconnectsAfterDrop 通道断开后自动重连（退避有界内回 healthy）。
func TestManagerReconnectsAfterDrop(t *testing.T) {
	var hellos, pings atomic.Int64
	var dropNext atomic.Bool
	handler, _ := tokenTS(&hellos, &pings)
	wrapped := func(conn net.Conn, line []byte) bool {
		if dropNext.Load() && parseFakeReq(line).Method == "ping" {
			dropNext.Store(false)
			return false // 模拟半开/远端关闭
		}
		return handler(conn, line)
	}
	addr, _ := startFakeTS(t, wrapped)
	m := fastManager(t, &tokenFake{token: "tok-1"})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := m.Register(ctx, "ctr-1", addr); err != nil {
		t.Fatalf("Register: %v", err)
	}
	waitState(t, m, "ctr-1", StateHealthy, time.Second)
	before := hellos.Load()

	dropNext.Store(true)
	// 等新握手落地（waitState 可能抢在断开生效前捕获旧 healthy——以新 hello 为准）
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && hellos.Load() == before {
		time.Sleep(5 * time.Millisecond)
	}
	if hellos.Load() == before {
		t.Fatal("断开后未见重连握手")
	}
	waitState(t, m, "ctr-1", StateHealthy, time.Second)
}

// TestManagerUnavailableLabelKeepsRetrying 退避封顶连续失败 → unavailable
// 标签（非终态）：仍按 cap 周期持续重试；auth 拒绝只标 token 缓存失效
// （每次尝试重取 token，重取频率被退避自然限流）。
func TestManagerUnavailableLabelKeepsRetrying(t *testing.T) {
	var hellos, pings atomic.Int64
	handler, rotate := tokenTS(&hellos, &pings)
	rotate("tok-other") // 恒不匹配 → auth_rejected
	addr, _ := startFakeTS(t, handler)
	tok := &tokenFake{token: "tok-1"}
	m := fastManager(t, tok)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := m.Register(ctx, "ctr-1", addr); err == nil {
		t.Fatal("auth 恒拒时 Register 不应成功")
	}
	snap := waitState(t, m, "ctr-1", StateUnavailable, 2*time.Second)
	if snap.LastErrorClass != "auth_rejected" {
		t.Fatalf("lastErrorClass = %q，应为 auth_rejected", snap.LastErrorClass)
	}

	// unavailable 后仍持续重试。尝试频率的证据 = GetOrCreate 计数（auth 拒绝
	// 标脏 → 每次尝试重取 token；被拒握手不计入 hellos——那是成功握手计数）
	getBefore, _ := tok.counts()
	time.Sleep(150 * time.Millisecond)
	getAfter, _ := tok.counts()
	if getAfter <= getBefore {
		t.Fatal("unavailable 标签后停止重试（应为持续低频重试）")
	}
	// 退避有界：150ms 内尝试次数受 cap（40ms）约束（防忙循环）
	if grew := getAfter - getBefore; grew > 8 {
		t.Fatalf("150ms 内重试 %d 次，疑似快速拨号循环", grew)
	}
	if s2, _ := m.Snapshot("ctr-1"); s2.State != StateUnavailable {
		t.Fatalf("标签被意外摘除: %+v", s2)
	}
}

// TestManagerRotationMakeBeforeBreak 轮换：watch 触发 → 重取 token → 新连接
// 认证成功才切换（旧连接在此前持续服务；旧凭据失效时刻 = 新握手成功瞬间）。
func TestManagerRotationMakeBeforeBreak(t *testing.T) {
	var hellos, pings atomic.Int64
	handler, rotate := tokenTS(&hellos, &pings)
	addr, peerEOF := startFakeTS(t, handler)
	tok := &tokenFake{token: "tok-1"}
	m := fastManager(t, tok)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Register(ctx, "ctr-1", addr); err != nil {
		t.Fatalf("Register: %v", err)
	}
	waitState(t, m, "ctr-1", StateHealthy, time.Second)
	getBefore, _ := tok.counts()
	helloBefore := hellos.Load()

	// 轮换：Secret 更新（live patch）+ watch 事件
	tok.setToken("tok-2")
	rotate("tok-2")
	tok.trigger()

	// 新握手成功 → 切换（snapshot 实例标识来自新 token）
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if snap, ok := m.Snapshot("ctr-1"); ok && snap.RuntimeInstanceID == "ri-tok-2" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if snap, _ := m.Snapshot("ctr-1"); snap.RuntimeInstanceID != "ri-tok-2" || snap.State != StateHealthy {
		t.Fatalf("轮换后未切换到新连接: %+v", snap)
	}
	if hellos.Load() <= helloBefore {
		t.Fatal("轮换未发起新握手")
	}
	getAfter, _ := tok.counts()
	if getAfter <= getBefore {
		t.Fatal("轮换未重取 token（watch 标脏失效）")
	}
	// 旧连接被关闭（make-before-break 的 break 半边）
	select {
	case <-peerEOF:
	case <-time.After(time.Second):
		t.Fatal("新连接接管后旧连接未被关闭")
	}
}

// TestManagerWatchResetsBackoffOnce 退避封顶后 watch 触发一次 → 重置退避
// （立即重试）；单次事件不形成快速拨号循环。相位对齐：先等一次封顶退避的
// 尝试落地（其后进入 ~cap×[0.8,1.2] 退避），再触发——若未重置，下次尝试
// 最早也要 cap×0.8 之后。
func TestManagerWatchResetsBackoffOnce(t *testing.T) {
	var hellos, pings atomic.Int64
	handler, rotate := tokenTS(&hellos, &pings)
	rotate("tok-other")
	addr, _ := startFakeTS(t, handler)
	tok := &tokenFake{token: "tok-1"}
	const capBackoff = 400 * time.Millisecond
	m := NewManager(testLogger(), tok)
	setTestParams(m, handleParams{backoffBase: 50 * time.Millisecond, backoffCap: capBackoff, pingEvery: 50 * time.Millisecond, pingTimeout: time.Second})

	regCtx, regCancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer regCancel()
	_ = m.Register(regCtx, "ctr-1", addr) // 预期失败（auth 恒拒）
	waitState(t, m, "ctr-1", StateUnavailable, 4*time.Second)

	// 相位对齐：等下一次封顶退避尝试落地（GetOrCreate 计数 = 尝试证据）
	gets := func() int { g, _ := tok.counts(); return g }
	base := gets()
	deadline := time.Now().Add(2 * capBackoff)
	for time.Now().Before(deadline) && gets() == base {
		time.Sleep(5 * time.Millisecond)
	}
	if gets() == base {
		t.Fatal("封顶退避期内无新尝试（重试停摆）")
	}
	// 立即触发 watch：重置后下次尝试 ≤ base(50ms)×1.2 ≈ 60ms；未重置则
	// ≥ cap×0.8 = 480ms。观察窗口 250ms 足以区分。
	tok.trigger()
	after := gets()
	deadline = time.Now().Add(250 * time.Millisecond)
	for time.Now().Before(deadline) && gets() == after {
		time.Sleep(5 * time.Millisecond)
	}
	if gets() == after {
		t.Fatal("watch 触发后 250ms 内未见重试（退避未重置）")
	}
	if grew := gets() - after; grew > 3 {
		t.Fatalf("单次 watch 触发 %d 次尝试，疑似快速拨号循环", grew)
	}
}

// TestManagerUnregisterDuringDial 注销发生在拨号期间：handle 不复活
// （tombstone 生效——迟到拨号结果不回装）。
func TestManagerUnregisterDuringDial(t *testing.T) {
	var hellos, pings atomic.Int64
	handler, _ := tokenTS(&hellos, &pings)
	addr, _ := startFakeTS(t, handler)
	tok := &tokenFake{token: "tok-1"}
	m := fastManager(t, tok)
	// 慢拨号：晚于 Register 超时与 Unregister 完成（不感知 ctx——模拟拨号
	// 已发出、结果迟到）
	setTestDialFunc(m, func(ctx context.Context, logger *slog.Logger, a string) (*TCPClient, error) {
		time.Sleep(300 * time.Millisecond)
		return DialTCP(context.Background(), logger, a)
	})

	regCtx, regCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer regCancel()
	_ = m.Register(regCtx, "ctr-1", addr) // 超时失败（拨号仍在途）
	if err := m.Unregister(context.Background(), "ctr-1"); err != nil {
		t.Fatalf("Unregister: %v", err)
	}
	time.Sleep(500 * time.Millisecond) // 等在途拨号落地
	if _, ok := m.Snapshot("ctr-1"); ok {
		t.Fatal("迟到拨号复活了已注销 handle（tombstone 失效）")
	}
	if _, watchCancels := tok.counts(); watchCancels == 0 {
		t.Fatal("注销未取消 watch")
	}
}

// blockTokens 阻塞至 ctx 取消（F2：注销应能停掉在途 token 获取）。
type blockTokens struct {
	started    chan struct{}
	cancelled  chan struct{}
	onceStart  sync.Once
	onceCancel sync.Once
}

func (b *blockTokens) GetOrCreate(ctx context.Context, _ string) (string, error) {
	b.onceStart.Do(func() { close(b.started) })
	<-ctx.Done()
	b.onceCancel.Do(func() { close(b.cancelled) })
	return "", ctx.Err()
}

func (b *blockTokens) Get(context.Context, string) (string, error) { return "", nil }
func (b *blockTokens) Delete(context.Context, string) error        { return nil }
func (b *blockTokens) Watch(string, func()) func()                 { return func() {} }

// TestManagerUnregisterCancelsTokenFetch token 获取使用 handle 生命周期
// context（review #90 F2）：Unregister 取消在途 k8s 请求，不悬挂后台 goroutine。
func TestManagerUnregisterCancelsTokenFetch(t *testing.T) {
	bt := &blockTokens{started: make(chan struct{}), cancelled: make(chan struct{})}
	m := NewManager(testLogger(), bt)
	setTestParams(m, handleParams{backoffBase: 5 * time.Millisecond, backoffCap: 20 * time.Millisecond, pingEvery: 20 * time.Millisecond, pingTimeout: time.Second})

	regDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		regDone <- m.Register(ctx, "ctr-1", "127.0.0.1:1") // 卡在 token 获取
	}()
	<-bt.started
	if err := m.Unregister(context.Background(), "ctr-1"); err != nil {
		t.Fatalf("Unregister: %v", err)
	}
	select {
	case <-bt.cancelled:
	case <-time.After(time.Second):
		t.Fatal("注销未取消在途 token 获取（ctx 未传播到 TokenSource）")
	}
	select {
	case err := <-regDone:
		if err == nil {
			t.Fatal("token 获取被取消时 Register 不应成功")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Register 未随取消返回")
	}
	if _, ok := m.Snapshot("ctr-1"); ok {
		t.Fatal("handle 未随注销移除")
	}
}

// TestManagerBackoffSchedule 退避时序（review #90 F3）：首次失败按 base 等待
// （首个重试延迟 ≈ 1s 起步语义，不预先翻倍）；unavailable 只在封顶后连续
// 5 次失败挂出（1 起步 + 3 爬坡 + 5 封顶 = 第 9 次尝试后才可见标签）。
func TestManagerBackoffSchedule(t *testing.T) {
	var hellos, pings atomic.Int64
	handler, rotate := tokenTS(&hellos, &pings)
	rotate("tok-other")
	addr, _ := startFakeTS(t, handler)
	tok := &tokenFake{token: "tok-1"}
	m := NewManager(testLogger(), tok)
	setTestParams(m, handleParams{backoffBase: 50 * time.Millisecond, backoffCap: 400 * time.Millisecond, pingEvery: 50 * time.Millisecond, pingTimeout: time.Second})

	regCtx, regCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer regCancel()
	_ = m.Register(regCtx, "ctr-1", addr)

	// 首个重试延迟 = base±20% jitter（调度余量放宽上限）
	stamps := tok.stamps()
	if len(stamps) < 2 {
		t.Fatalf("退避期内未发生重试: %d 次取 token", len(stamps))
	}
	if gap := stamps[1].Sub(stamps[0]); gap < 40*time.Millisecond || gap > 3*50*time.Millisecond {
		t.Fatalf("首个重试延迟 = %v，应在 base(50ms) 附近（先睡当前值再翻倍）", gap)
	}

	// 封顶计数：标签出现在第 9 次尝试之后（poll 间隔 5ms << cap 400ms，
	// 观察到标签时下一次尝试尚未发起）
	waitState(t, m, "ctr-1", StateUnavailable, 3*time.Second)
	gets, _ := tok.counts()
	if gets < 9 || gets > 10 {
		t.Fatalf("unavailable 挂出时尝试次数 = %d，应为 9（1 起步 + 3 爬坡 + 5 封顶）±1", gets)
	}
}

// TestManagerServeDropBackoff 断线重连退避（#92 live 乒乓对策）：serve 断线
// 后须先睡 base 退避再重连（jitter 下限 0.8×base），而非立即拨号。
func TestManagerServeDropBackoff(t *testing.T) {
	var hellos, pings atomic.Int64
	handler, _ := tokenTS(&hellos, &pings)

	// 可控断连：drop 置位后下一次 ping 由服务端关闭连接
	drop := make(chan struct{}, 1)
	wrapped := func(conn net.Conn, line []byte) bool {
		select {
		case <-drop:
			return false // 直接断：serve 经 client.Done 或 ping 失败感知
		default:
		}
		return handler(conn, line)
	}
	addr, peerEOF := startFakeTS(t, wrapped)

	tok := &tokenFake{token: "tok-1"}
	m := NewManager(testLogger(), tok)
	setTestParams(m, handleParams{backoffBase: 120 * time.Millisecond, backoffCap: 400 * time.Millisecond, pingEvery: 20 * time.Millisecond, pingTimeout: 500 * time.Millisecond})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Register(ctx, "ctr-1", addr); err != nil {
		t.Fatalf("Register: %v", err)
	}
	waitState(t, m, "ctr-1", StateHealthy, time.Second)
	helloBefore := hellos.Load()

	// 制造断连并记时刻（EOF = 服务端已关）
	drop <- struct{}{}
	select {
	case <-peerEOF:
	case <-time.After(time.Second):
		t.Fatal("未观察到服务端断连")
	}
	eofAt := time.Now()

	// 重连成功（第二次 hello），且与断连时刻间隔 ≥ 0.8×base（jitter 下限，
	// 留 10ms 调度余量）；上限 2s 防挂死
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && hellos.Load() <= helloBefore {
		time.Sleep(5 * time.Millisecond)
	}
	if hellos.Load() <= helloBefore {
		t.Fatal("断线后未发生重连")
	}
	if gap := time.Since(eofAt); gap < 86*time.Millisecond {
		t.Fatalf("断线后 %v 即重连，未走基础退避（base=120ms，jitter 下限 96ms）", gap)
	}
	// 退避结束后恢复健康——waitState 轮询而非立即断言：hellos 计数在服务端
	// 收到 hello 即 +1，客户端「收到 hello-ok → swap → 置 healthy」还有半程
	// RTT + 调度窗口（-race 下放大），立即断言抖动（main CI 实证）
	waitState(t, m, "ctr-1", StateHealthy, 2*time.Second)
}

// TestManagerOnEventBridgeDeliversNotifications tcp 事件桥（F1 修复回归）：
// worker 通知帧经 OnDefault → emitEvent 打 containerID 标签送达 OnEvent 消费方。
// 修复前该链路断裂：emitEvent 零调用点，通知帧在 frameEngine 静默丢弃——
// worker 内 turn 可执行，Go 侧 session 状态永不更新（#92 会话事件回传缺口）。
func TestManagerOnEventBridgeDeliversNotifications(t *testing.T) {
	var hellos, pings atomic.Int64
	handler, _ := tokenTS(&hellos, &pings)
	// ping 应答后推一帧 session.started（transport_test.go:96 同模式）
	wrapped := func(conn net.Conn, line []byte) bool {
		if parseFakeReq(line).Method == "ping" {
			handler(conn, line)
			writeFakeFrame(conn, map[string]any{"method": "session.started", "params": map[string]any{"sessionId": "sess-live"}})
			return true
		}
		return handler(conn, line)
	}
	addr, _ := startFakeTS(t, wrapped)

	type labeled struct {
		container string
		evt       Event
	}
	events := make(chan labeled, 4)
	tok := &tokenFake{token: "tok-1"}
	m := NewManager(testLogger(), tok)
	m.OnEvent(func(containerID string, evt Event) {
		select {
		case events <- labeled{containerID, evt}:
		default:
		}
	})
	setTestParams(m, handleParams{backoffBase: 5 * time.Millisecond, backoffCap: 40 * time.Millisecond, pingEvery: 20 * time.Millisecond, pingTimeout: 500 * time.Millisecond})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Register(ctx, "ctr-live", addr); err != nil {
		t.Fatalf("Register: %v", err)
	}
	waitState(t, m, "ctr-live", StateHealthy, time.Second)

	select {
	case got := <-events:
		if got.container != "ctr-live" || got.evt.Method != "session.started" {
			t.Fatalf("事件标签/方法不符: container=%q method=%q", got.container, got.evt.Method)
		}
		var p struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(got.evt.Params, &p); err != nil || p.SessionID != "sess-live" {
			t.Fatalf("params 不符: %s err=%v", got.evt.Params, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("通知事件未到达 OnEvent 回调（桥接断裂）")
	}
}

// TestManagerOnEventBridgeSurvivesReconnect 桥随连接重建（F1 根因回归）：
// 每次 dial 是新 frameEngine，桥必须逐连接注册。首连断开、仅在第二连上推
// 事件——重连后事件仍达 OnEvent。
func TestManagerOnEventBridgeSurvivesReconnect(t *testing.T) {
	var hellos, pings atomic.Int64
	handler, _ := tokenTS(&hellos, &pings)
	wrapped := func(conn net.Conn, line []byte) bool {
		req := parseFakeReq(line)
		if req.Method != "ping" {
			return handler(conn, line)
		}
		if hellos.Load() == 1 {
			return false // 断开首连，触发退避重连
		}
		handler(conn, line)
		writeFakeFrame(conn, map[string]any{"method": "session.ended", "params": map[string]any{"sessionId": "sess-2", "status": "completed"}})
		return true
	}
	addr, peerEOF := startFakeTS(t, wrapped)

	type labeled struct {
		container string
		method    string
	}
	events := make(chan labeled, 4)
	tok := &tokenFake{token: "tok-1"}
	m := NewManager(testLogger(), tok)
	m.OnEvent(func(containerID string, evt Event) {
		select {
		case events <- labeled{containerID, evt.Method}:
		default:
		}
	})
	setTestParams(m, handleParams{backoffBase: 5 * time.Millisecond, backoffCap: 40 * time.Millisecond, pingEvery: 20 * time.Millisecond, pingTimeout: 500 * time.Millisecond})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Register(ctx, "ctr-live", addr); err != nil {
		t.Fatalf("Register: %v", err)
	}
	waitState(t, m, "ctr-live", StateHealthy, time.Second)

	// 首连被服务端断开 → 退避重连（第二连）→ 第二连的 ping 后推事件
	select {
	case <-peerEOF:
	case <-time.After(time.Second):
		t.Fatal("未观察到首连断开")
	}
	waitState(t, m, "ctr-live", StateHealthy, 2*time.Second)

	select {
	case got := <-events:
		if got.container != "ctr-live" || got.method != "session.ended" {
			t.Fatalf("重连后事件标签/方法不符: container=%q method=%q", got.container, got.method)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("重连后通知事件未到达 OnEvent（桥未随连接重建注册）")
	}
}

// TestManagerServeDropSetsReconnectingDuringBackoff F2 修复回归：断线确认后
// 快照须立即离开 healthy（serveDropped 分支先置 reconnecting 再退避），
// 不等退避结束——退避窗口内报 healthy 是通道状态失真。
func TestManagerServeDropSetsReconnectingDuringBackoff(t *testing.T) {
	var hellos, pings atomic.Int64
	handler, _ := tokenTS(&hellos, &pings)
	drop := make(chan struct{}, 1)
	wrapped := func(conn net.Conn, line []byte) bool {
		select {
		case <-drop:
			return false
		default:
		}
		return handler(conn, line)
	}
	addr, peerEOF := startFakeTS(t, wrapped)

	tok := &tokenFake{token: "tok-1"}
	m := NewManager(testLogger(), tok)
	// base 放大：jitter 下限 0.8×300=240ms，退避窗口内可稳定采样
	setTestParams(m, handleParams{backoffBase: 300 * time.Millisecond, backoffCap: time.Second, pingEvery: 20 * time.Millisecond, pingTimeout: 500 * time.Millisecond})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.Register(ctx, "ctr-1", addr); err != nil {
		t.Fatalf("Register: %v", err)
	}
	waitState(t, m, "ctr-1", StateHealthy, time.Second)

	drop <- struct{}{}
	select {
	case <-peerEOF:
	case <-time.After(time.Second):
		t.Fatal("未观察到服务端断连")
	}

	// 断线确认后 150ms 内必须观察到 reconnecting（远小于退避下限 240ms）
	deadline := time.Now().Add(150 * time.Millisecond)
	sawReconnecting := false
	for time.Now().Before(deadline) {
		if snap, ok := m.Snapshot("ctr-1"); ok && snap.State == StateReconnecting {
			sawReconnecting = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !sawReconnecting {
		snap, _ := m.Snapshot("ctr-1")
		t.Fatalf("退避窗口内快照未离开 healthy: %+v", snap)
	}
	// 仍在退避窗口内（<240ms）：不得翻回 healthy
	time.Sleep(50 * time.Millisecond)
	if snap, _ := m.Snapshot("ctr-1"); snap.State == StateHealthy {
		t.Fatal("退避未结束快照已翻回 healthy（未走退避？）")
	}
	// 退避结束后恢复健康
	waitState(t, m, "ctr-1", StateHealthy, 2*time.Second)
}
