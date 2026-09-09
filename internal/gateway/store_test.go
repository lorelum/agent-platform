package gateway

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"testing"
	"time"
)

func testFields() map[string]string {
	return map[string]string{
		SecretKeyUpstreamBaseURL: "http://upstream.example:3000",
		SecretKeyUpstreamAPIKey:  "test-upstream-key-1",
		SecretKeyAdminToken:      "test-admin-token-1",
	}
}

// startTestStore 注入 Permissive 矩阵策略：大量代理/管理面测试以 httptest
// 随机端口 + 127.0.0.1 作真实上游。生产矩阵（ADR 0004）的覆盖在
// TestValidateUpstreamOrigin / TestBuildSnapshot / TestApplyUpstreamPortMatrix / k8srest 集成（:3000 字段）。
func startTestStore(t *testing.T, fake *FakeSecretStore) *Store {
	t.Helper()
	s, err := StartStore(context.Background(), fake, StoreOptions{
		BackoffBase:  time.Millisecond,
		BackoffMax:   5 * time.Millisecond,
		PatchTimeout: 2 * time.Second,
		Matrix:       UpstreamMatrixPolicy{Permissive: true},
	})
	if err != nil {
		t.Fatalf("StartStore: %v", err)
	}
	t.Cleanup(s.Close)
	// 等待 watch 真正建立，否则测试注入的事件会发向空 watcher 集合而丢失
	eventually(t, "watch 建立", func() bool { return fake.WatcherCount() > 0 })
	return s
}

// eventually：controller/watch 异步传播，测试轮询等待（上限 2s，步进 2ms）。
func eventually(t *testing.T, msg string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("条件未满足: %s", msg)
}

func TestStartStoreFailClosed(t *testing.T) {
	// 初始 Get 失败
	fake := NewFakeSecretStore(testFields())
	fake.FailNextGet(errors.New("apiserver 不可达"))
	if _, err := StartStore(context.Background(), fake, StoreOptions{}); err == nil {
		t.Fatal("初始 Get 失败应 fail-closed 报错")
	}

	// 内容非法（URL 带 path）
	bad := NewFakeSecretStore(testFields())
	bad.ExternalPatch(map[string]string{SecretKeyUpstreamBaseURL: "http://h:3000/v1"})
	if _, err := StartStore(context.Background(), bad, StoreOptions{}); err == nil || !strings.Contains(err.Error(), "path") {
		t.Fatalf("非法 URL 应 fail-closed, got %v", err)
	}

	// 缺 admin-token
	missing := NewFakeSecretStore(testFields())
	missing.ExternalPatch(map[string]string{SecretKeyAdminToken: ""})
	if _, err := StartStore(context.Background(), missing, StoreOptions{}); err == nil || !strings.Contains(err.Error(), "admin token") {
		t.Fatalf("缺 admin-token 应 fail-closed, got %v", err)
	}

	// Secret 不存在
	gone := NewFakeSecretStore(testFields())
	gone.ExternalDelete()
	if _, err := StartStore(context.Background(), gone, StoreOptions{}); !errors.Is(err, ErrSecretNotFound) {
		t.Fatalf("Secret 不存在应 fail-closed 返回 ErrSecretNotFound, got %v", err)
	}
}

func TestStartStoreBootTimeoutFailClosed(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	fake.DelayGet = 5 * time.Second // 初始读取永不完成
	start := time.Now()
	_, err := StartStore(context.Background(), fake, StoreOptions{
		BootTimeout: 80 * time.Millisecond, PatchTimeout: time.Second,
		BackoffBase: time.Millisecond, BackoffMax: 5 * time.Millisecond,
	})
	if err == nil || !strings.Contains(err.Error(), "初始读取") {
		t.Fatalf("初始读取超时应 fail-closed 报错, got %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("初始读取必须受 BootTimeout 上限约束: %v", d)
	}
}

// 回归 PR #67 review M1：入口用带超时/取消的包装 ctx 启动、bootstrap 完成后
// 立即 cancel——controller/watch 必须存活（热载与 PUT 写回不静默失效）。
// 旧实现把传入 ctx 当 Store 生命周期父级，本用例在旧代码下热载永不生效。
func TestStartStoreBootstrapCtxExpiryDoesNotKillStore(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	fake.DelayGet = 20 * time.Millisecond
	bootCtx, bootCancel := context.WithTimeout(context.Background(), time.Second)
	s, err := StartStore(bootCtx, fake, StoreOptions{
		BackoffBase: time.Millisecond, BackoffMax: 5 * time.Millisecond, PatchTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("StartStore: %v", err)
	}
	defer s.Close()
	eventually(t, "watch 建立", func() bool { return fake.WatcherCount() > 0 })
	bootCancel() // 模拟入口的 bootstrap ctx 结束（旧入口行为）

	fake.ExternalPatch(map[string]string{SecretKeyUpstreamAPIKey: "test-upstream-key-2"})
	eventually(t, "bootstrap ctx 取消后热载仍工作", func() bool {
		return s.Load().UpstreamAPIKey == "test-upstream-key-2"
	})

	changed, _, err := s.Apply(context.Background(), nil, ptr("test-upstream-key-3"))
	if err != nil || !changed {
		t.Fatalf("PUT 写回应存活: changed=%v err=%v", changed, err)
	}
	eventually(t, "写回 synced", func() bool {
		return s.Persist().Status == PersistSynced && s.Persist().ResourceVersion == "3"
	})
}

func TestApplyIdenticalNoOp(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)

	sameURL := testFields()[SecretKeyUpstreamBaseURL]
	changed, gen, err := s.Apply(context.Background(), nil, nil)
	if err != nil || changed || gen != 1 {
		t.Fatalf("空 apply 应幂等: changed=%v gen=%d err=%v", changed, gen, err)
	}
	changed, gen, err = s.Apply(context.Background(), &sameURL, nil)
	if err != nil || changed || gen != 1 {
		t.Fatalf("同值 apply 应幂等: changed=%v gen=%d err=%v", changed, gen, err)
	}
	if p := s.Persist(); p.Status != PersistSynced || p.ResourceVersion != "1" {
		t.Fatalf("幂等 apply 不应触发 patch: %+v", p)
	}
	if data, rv, _ := fake.Get(context.Background()); rv != "1" || string(data.Fields[SecretKeyUpstreamAPIKey]) != "test-upstream-key-1" {
		t.Fatal("Secret 不应被修改")
	}
}

// TestApplyUpstreamPortMatrix：生产端口矩阵（零值策略）贯穿 admin apply 路径——
// 矩阵外 URL 拒绝；https 默认 443 接受；显式 :443 与裸 host 等价（幂等不推进
// generation，Secret 写回收敛到规范形）（ADR 0004 / Issue #71 验收）。
func TestApplyUpstreamPortMatrix(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	// 显式 StartStore（不走 startTestStore）：本测试专测零值生产策略
	s, err := StartStore(context.Background(), fake, StoreOptions{
		BackoffBase:  time.Millisecond,
		BackoffMax:   5 * time.Millisecond,
		PatchTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	eventually(t, "watch 建立", func() bool { return fake.WatcherCount() > 0 })

	for _, bad := range []string{
		"http://api.example.com",       // http 无端口（默认 80）
		"http://api.example.com:80",    // http 显式 80
		"http://api.example.com:8443",  // http 非 3000
		"https://api.example.com:3000", // https 非 443
		"https://api.example.com:8443", // https 非 443
		// 地址类别矩阵（F2/F5）：静态可知的部署外目标一律拒绝
		"http://10.1.2.3:3000",      // http 私网 literal（172.18 DNAT 例外之外）
		"https://192.168.1.5",       // https 私网 literal
		"https://[2001:db8::1]",     // IPv6 literal（IPv4-only）
		"https://[2001:db8::1]:443", // IPv6 literal 显式 443
	} {
		if _, _, err := s.Apply(context.Background(), ptr(bad), nil); err == nil {
			t.Errorf("Apply(%q) 应被目标矩阵拒绝", bad)
		}
	}
	if s.Load().Generation != 1 {
		t.Fatalf("全部被拒后 generation 不应推进: %d", s.Load().Generation)
	}

	direct := "https://api.example.com"
	changed, gen, err := s.Apply(context.Background(), ptr(direct), nil)
	if err != nil || !changed || gen != 2 {
		t.Fatalf("https 直连应接受: changed=%v gen=%d err=%v", changed, gen, err)
	}
	if got := s.Load().UpstreamOrigin.String(); got != direct {
		t.Fatalf("生效 origin: %q", got)
	}

	// 显式 :443 ≡ 裸 host：等价 PUT 幂等。Secret 写回语义（F3 精确化）：
	// 真变更触发的写回一律写规范形（上一步已把 Secret 收敛为裸 host），
	// 纯等价 PUT 不触发写回——Secret 保留原文（见 TestStartStoreExplicit443InMemory）。
	explicit443 := "https://api.example.com:443"
	changed, gen, err = s.Apply(context.Background(), ptr(explicit443), nil)
	if err != nil || changed || gen != 2 {
		t.Fatalf("等价 :443 应幂等: changed=%v gen=%d err=%v", changed, gen, err)
	}
	eventually(t, "写回完成", func() bool { return s.Persist().Status == PersistSynced })
	if data, _, _ := fake.Get(context.Background()); string(data.Fields[SecretKeyUpstreamBaseURL]) != direct {
		t.Fatalf("Secret 应为规范形（真变更写回所写）: %q", data.Fields[SecretKeyUpstreamBaseURL])
	}
}

// TestStartStoreExplicit443InMemory（评审 F3）：初始 Secret 就是显式 :443 的
// 非规范形——内存/展示规范化为裸 host，generation 不额外增加，且不主动写回
// （等价 PUT 也不触发）。「规范化」的语义边界：内存等价 + 写回时写规范形，
// 不为格式收敛单独 patch Secret（避免无意义写回与 echo 循环）。
func TestStartStoreExplicit443InMemory(t *testing.T) {
	fake := NewFakeSecretStore(map[string]string{
		SecretKeyUpstreamBaseURL: "https://api.example.com:443",
		SecretKeyUpstreamAPIKey:  "test-upstream-key-1",
		SecretKeyAdminToken:      "test-admin-token-1",
	})
	s, err := StartStore(context.Background(), fake, StoreOptions{
		BackoffBase:  time.Millisecond,
		BackoffMax:   5 * time.Millisecond,
		PatchTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if got := s.Load().UpstreamOrigin.String(); got != "https://api.example.com" {
		t.Fatalf("内存应为规范形（裸 host）: %q", got)
	}
	if s.Load().Generation != 1 {
		t.Fatalf("初始 generation 应为 1（不为规范化增加）: %d", s.Load().Generation)
	}
	// 纯等价 PUT 幂等：不触发 Secret patch（rv 保持 1）
	if changed, gen, err := s.Apply(context.Background(), ptr("https://api.example.com:443"), nil); err != nil || changed || gen != 1 {
		t.Fatalf("等价 PUT 应幂等: changed=%v gen=%d err=%v", changed, gen, err)
	}
	if data, rv, _ := fake.Get(context.Background()); rv != "1" || string(data.Fields[SecretKeyUpstreamBaseURL]) != "https://api.example.com:443" {
		t.Fatalf("Secret 应保留原文 :443（不为格式收敛单独写回）: rv=%s url=%q", rv, data.Fields[SecretKeyUpstreamBaseURL])
	}
}

// TestUpstreamChangeAuditLog：上游配置生效审计（ADR 0004）——admin 与
// secret-watch 两个来源各留痕：host + key 指纹 + generation；
// 明文 key 绝不进日志（密钥红线）。
func TestUpstreamChangeAuditLog(t *testing.T) {
	// log 写在 controller goroutine、断言读在测试 goroutine——必须同步
	// （CI -race 下裸 bytes.Buffer 是 data race；等待也用同一把锁轮询）。
	lb := &lockedBuffer{}
	fake := NewFakeSecretStore(testFields())
	s, err := StartStore(context.Background(), fake, StoreOptions{
		Log:          log.New(lb, "", 0),
		BackoffBase:  time.Millisecond,
		BackoffMax:   5 * time.Millisecond,
		PatchTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	eventually(t, "watch 建立", func() bool { return fake.WatcherCount() > 0 })

	// 来源一：admin apply（https 直连 + 换 key）
	if _, _, err := s.Apply(context.Background(), ptr("https://api.example.com"), ptr("test-upstream-key-2")); err != nil {
		t.Fatal(err)
	}
	adminLine := "source=admin upstream=api.example.com key=" + KeyFingerprint("test-upstream-key-2") + " generation=2"
	eventually(t, "admin 审计行落盘", func() bool { return strings.Contains(lb.String(), adminLine) })
	// 来源二：外部直改 Secret（kubectl patch 路径）
	fake.ExternalPatch(map[string]string{
		SecretKeyUpstreamBaseURL: "https://api2.example.com",
		SecretKeyUpstreamAPIKey:  "test-upstream-key-3",
	})
	watchLine := "source=secret-watch upstream=api2.example.com key=" + KeyFingerprint("test-upstream-key-3") + " generation=3"
	eventually(t, "watch 审计行落盘", func() bool { return strings.Contains(lb.String(), watchLine) })
	eventually(t, "写回/watch 收敛", func() bool { return s.Persist().Status == PersistSynced })

	got := lb.String()
	for _, plaintext := range []string{"test-upstream-key-2", "test-upstream-key-3"} {
		if strings.Contains(got, plaintext) {
			t.Errorf("审计日志不得含明文 key %q（密钥红线）\ngot:\n%s", plaintext, got)
		}
	}
}

// lockedBuffer：并发安全的日志 sink（controller 写 / 测试读）。
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestApplyChangePersists(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)

	changed, gen, err := s.Apply(context.Background(), nil, ptr("test-upstream-key-2"))
	if err != nil || !changed || gen != 2 {
		t.Fatalf("有效变更: changed=%v gen=%d err=%v", changed, gen, err)
	}
	eventually(t, "写回完成转 synced", func() bool { return s.Persist().Status == PersistSynced })
	if p := s.Persist(); p.ResourceVersion != "2" {
		t.Fatalf("resourceVersion 应推进到 2: %+v", p)
	}
	if s.Load().UpstreamAPIKey != "test-upstream-key-2" {
		t.Fatal("内存快照应已切换")
	}
	data, _, _ := fake.Get(context.Background())
	if string(data.Fields[SecretKeyUpstreamAPIKey]) != "test-upstream-key-2" {
		t.Fatal("Secret 应已写回")
	}
}

func TestApplyPendingWindow(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	fake.OnPatchEnter = make(chan struct{}, 1)
	fake.BlockPatch = make(chan struct{})
	s := startTestStore(t, fake)

	changed, _, err := s.Apply(context.Background(), nil, ptr("test-upstream-key-2"))
	if err != nil || !changed {
		t.Fatalf("apply: changed=%v err=%v", changed, err)
	}
	// patch 被阻塞期间：persistence 停留在 pending（202 语义的窗口证据）
	if p := s.Persist(); p.Status != PersistPending {
		t.Fatalf("写回阻塞期间应为 pending: %+v", p)
	}
	select {
	case <-fake.OnPatchEnter:
	case <-time.After(time.Second):
		t.Fatal("patch 未进入")
	}
	close(fake.BlockPatch)
	eventually(t, "patch 完成转 synced", func() bool { return s.Persist().Status == PersistSynced })
}

func TestApplyPatchFailureKeepsMemory(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	fake.FailNextPatch(errors.New("patch 网络错误"))
	s := startTestStore(t, fake)

	changed, _, err := s.Apply(context.Background(), nil, ptr("test-upstream-key-2"))
	if err != nil || !changed {
		t.Fatalf("apply: changed=%v err=%v", changed, err)
	}
	eventually(t, "写回失败标记 failed", func() bool { return s.Persist().Status == PersistFailed })
	if p := s.Persist(); !strings.Contains(p.LastError, "patch 网络错误") {
		t.Fatalf("LastError 应含非敏感摘要: %+v", p)
	}
	if s.Load().UpstreamAPIKey != "test-upstream-key-2" {
		t.Fatal("内存应保持新配置（运行期不回滚）")
	}
	data, _, _ := fake.Get(context.Background())
	if string(data.Fields[SecretKeyUpstreamAPIKey]) != "test-upstream-key-1" {
		t.Fatal("Secret 应保持旧值（写回失败）")
	}
}

func TestWatchExternalPatchHotReload(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)

	fake.ExternalPatch(map[string]string{
		SecretKeyUpstreamAPIKey: "test-upstream-key-2",
		SecretKeyAdminToken:     "test-admin-token-2",
	})
	eventually(t, "外部 patch 热载", func() bool {
		return s.Load().UpstreamAPIKey == "test-upstream-key-2" && s.AdminToken() == "test-admin-token-2"
	})
	if s.Load().Generation != 2 || s.Persist().Status != PersistSynced || s.Persist().ResourceVersion != "2" {
		t.Fatalf("热载后状态: gen=%d persist=%+v", s.Load().Generation, s.Persist())
	}
}

func TestWatchInvalidContentKeepsLastKnownGood(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)

	fake.ExternalPatch(map[string]string{SecretKeyUpstreamBaseURL: "http://h:3000/v1"})
	eventually(t, "坏内容标记 failed", func() bool { return s.Persist().Status == PersistFailed })
	if !strings.Contains(s.Persist().LastError, "内容非法") {
		t.Fatalf("LastError: %+v", s.Persist())
	}
	if s.Load().UpstreamOrigin.String() != "http://upstream.example:3000" || s.Load().Generation != 1 {
		t.Fatal("应保留 last-known-good")
	}

	// 恢复后自动重新 ready
	fake.ExternalPatch(map[string]string{SecretKeyUpstreamBaseURL: "http://upstream2.example:3000"})
	eventually(t, "恢复后重新 synced 且生效", func() bool {
		return s.Persist().Status == PersistSynced && s.Load().UpstreamOrigin.String() == "http://upstream2.example:3000"
	})
}

func TestWatchDeleteKeepsLastKnownGood(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)

	fake.ExternalDelete()
	eventually(t, "删除标记 failed", func() bool { return s.Persist().Status == PersistFailed })
	if !strings.Contains(s.Persist().LastError, "删除") {
		t.Fatalf("LastError 应说明删除: %+v", s.Persist())
	}
	if s.Load() == nil || s.Load().UpstreamAPIKey != "test-upstream-key-1" {
		t.Fatal("删除后应继续持 last-known-good 服务")
	}
}

// 回归 PR #67 review M3：resourceVersion 是 apiserver 的 opaque 值。
// echo 去重按内容；事件生效按流序——rv-a / rv-10 / rv-2 这类非数字游标
// 不得因数值/字典序比较被误判新旧（旧实现的 ParseUint+字符串兜底会丢弃它们）。
func TestWatchEchoDedupByContentAndOpaqueRVStreamOrder(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)

	// 自身写回 echo（内容与当前一致；RV 任意形式）不 bump generation
	if changed, _, _ := s.Apply(context.Background(), nil, ptr("test-upstream-key-2")); !changed {
		t.Fatal("首次应变更")
	}
	eventually(t, "写回完成", func() bool { return s.Persist().Status == PersistSynced })
	data, rv, _ := fake.Get(context.Background())
	fake.Emit(Event{Type: EventModified, RV: rv, Data: data})
	fake.Emit(Event{Type: EventModified, RV: "opaque-cursor", Data: data})
	time.Sleep(50 * time.Millisecond)
	if s.Load().Generation != 2 {
		t.Fatalf("内容一致的 echo 不得递增 generation: %d", s.Load().Generation)
	}

	// 流序 + 内容决定生效，与 RV 文本无关
	for i, tc := range []struct{ rv, key string }{
		{"rv-a", "test-upstream-key-3"},
		{"rv-10", "test-upstream-key-4"},
		{"rv-2", "test-upstream-key-5"}, // 数值与字典序均小于 rv-10，仍须生效
	} {
		fields := testFields()
		fields[SecretKeyUpstreamAPIKey] = tc.key
		fake.Emit(Event{Type: EventModified, RV: tc.rv, Data: SecretData{Fields: fieldsToBytes(fields)}})
		want := uint64(3 + i)
		eventually(t, "非数字 RV 事件按流序生效 "+tc.rv, func() bool {
			return s.Load().UpstreamAPIKey == tc.key && s.Load().Generation == want
		})
	}
}

func TestBookmarkUpdatesOpaqueCursor(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)

	fake.Emit(Event{Type: EventBookmark, RV: "opaque-99"})
	eventually(t, "bookmark 推进游标", func() bool { return s.Persist().ResourceVersion == "opaque-99" })
	if s.Persist().Status != PersistSynced {
		t.Fatal("bookmark 不改变状态")
	}

	// 游标不拦截后续事件：任意 RV 形式的 MODIFIED 照常生效（无 RV 比较）
	fields := testFields()
	fields[SecretKeyUpstreamAPIKey] = "test-upstream-key-2"
	fake.Emit(Event{Type: EventModified, RV: "rv-2", Data: SecretData{Fields: fieldsToBytes(fields)}})
	eventually(t, "游标后事件仍生效", func() bool {
		return s.Load().UpstreamAPIKey == "test-upstream-key-2" && s.Load().Generation == 2
	})
}

func fieldsToBytes(m map[string]string) map[string][]byte {
	out := make(map[string][]byte, len(m))
	for k, v := range m {
		out[k] = []byte(v)
	}
	return out
}

func TestLWWExternalWinsWhenWrittenLater(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)

	// admin apply 写入 rv2；随后外部写入 rv3 —— 最后写入 Secret 成功者获胜。
	// key 生效与 rv 游标推进是两个独立 atomic：轮询谓词必须同时覆盖两者，
	// 否则观测可能落在 snap.Store 与 setPersist 之间（TOCTOU，瞬时误报）。
	if _, _, err := s.Apply(context.Background(), nil, ptr("test-upstream-key-2")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "apply 写回完成", func() bool { return s.Persist().Status == PersistSynced })
	fake.ExternalPatch(map[string]string{SecretKeyUpstreamAPIKey: "test-upstream-key-3"})
	eventually(t, "外部后写获胜", func() bool {
		return s.Load().UpstreamAPIKey == "test-upstream-key-3" && s.Persist().ResourceVersion == "3"
	})
}

// 回归 PR #67 review 残留 S1：写回失败（persistence=failed）后，运维经
// kubectl patch 补写与当前内存 snapshot 一致的正确值——内容一致的合法事件
// 必须把 failed 收敛回 synced（旧实现只认 pending，failed 永不清除）。
func TestPatchFailureThenExternalConvergeRecoversSynced(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	fake.FailNextPatch(errors.New("patch 网络错误"))
	s := startTestStore(t, fake)

	if changed, _, err := s.Apply(context.Background(), nil, ptr("test-upstream-key-2")); err != nil || !changed {
		t.Fatalf("apply: changed=%v err=%v", changed, err)
	}
	eventually(t, "写回失败标记 failed", func() bool { return s.Persist().Status == PersistFailed })
	if s.Persist().LastError == "" {
		t.Fatal("failed 应携带 lastError")
	}

	// 运维补写与内存一致的正确值（fake: 失败 patch 不递增 rv → ExternalPatch 到 2）
	fake.ExternalPatch(map[string]string{SecretKeyUpstreamAPIKey: "test-upstream-key-2"})
	eventually(t, "同内容补写收敛回 synced", func() bool { return s.Persist().Status == PersistSynced })
	p := s.Persist()
	if p.LastError != "" {
		t.Fatalf("lastError 应清除: %+v", p)
	}
	if p.ResourceVersion != "2" {
		t.Fatalf("游标应随同内容事件推进: %+v", p)
	}
	if s.Load().Generation != 2 || s.Load().UpstreamAPIKey != "test-upstream-key-2" {
		t.Fatal("内容一致不得 bump generation / 不得改变内存")
	}
}

// 删除/坏内容 failed 后恢复原值（内容与内存一致）同样收敛 synced；
// relist 合成 MODIFIED 与 watch 事件走同一 handleEvent 路径，分支级覆盖即端到端覆盖。
func TestFailedStateRecoversOnSameContentRestore(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)

	// 坏内容 → failed（内存持 last-known-good）
	fake.ExternalPatch(map[string]string{SecretKeyUpstreamBaseURL: "http://h:3000/v1"})
	eventually(t, "坏内容标记 failed", func() bool { return s.Persist().Status == PersistFailed })

	// 恢复为与内存一致的原值（内容相等路径）
	orig := testFields()
	fake.ExternalPatch(map[string]string{SecretKeyUpstreamBaseURL: orig[SecretKeyUpstreamBaseURL]})
	eventually(t, "恢复原值收敛 synced", func() bool { return s.Persist().Status == PersistSynced })
	if s.Persist().LastError != "" || s.Load().Generation != 1 {
		t.Fatalf("恢复后状态: %+v gen=%d", s.Persist(), s.Load().Generation)
	}
}

func TestWatchErrorTriggersRelist(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	fake.FailNextWatch(errors.New("connection reset by peer")) // 第一次 Watch 立即失败
	s, err := StartStore(context.Background(), fake, StoreOptions{
		BackoffBase: time.Millisecond, BackoffMax: 2 * time.Millisecond, PatchTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("StartStore: %v", err)
	}
	t.Cleanup(s.Close)

	eventually(t, "watch 重连（第二次 Watch 建立）", func() bool { return fake.WatchCallCount() >= 2 })
	// 重连后 live watch 正常传播外部变更
	fake.ExternalPatch(map[string]string{SecretKeyUpstreamAPIKey: "test-upstream-key-2"})
	eventually(t, "重连后事件生效", func() bool { return s.Load().UpstreamAPIKey == "test-upstream-key-2" })
}

func TestUnknownEventTypeNotSilentlyApplied(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)
	fake.Emit(Event{Type: EventType("WEIRD"), RV: "999"})
	time.Sleep(50 * time.Millisecond)
	if s.Load().Generation != 1 {
		t.Fatal("未知事件类型不得改变配置")
	}
}

func ptr[T any](v T) *T { return &v }
