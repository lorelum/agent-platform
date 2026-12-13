package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func testFields() map[string]string {
	return map[string]string{
		SecretKeyUpstreamBaseURL: "http://upstream.infra-prod.svc:3000",
		SecretKeyUpstreamAPIKey:  "test-upstream-key-1",
		SecretKeyAdminToken:      "test-admin-token-1",
	}
}

// startTestStore 注入 Permissive 矩阵策略：大量代理/管理面测试以 httptest
// 随机端口 + 127.0.0.1 作真实上游。生产矩阵（ADR 0004）的覆盖在
// TestValidateUpstreamOrigin / TestBuildSnapshot / TestApplyUpstreamPortMatrix / k8srest 集成（:3000 字段）。
func startTestStore(t *testing.T, fake *FakeSecretStore) *Store {
	t.Helper()
	return startTestStoreWithBodyLimit(t, fake, 0)
}

func startTestStoreWithBodyLimit(t *testing.T, fake *FakeSecretStore, maxBodyBytes int64) *Store {
	t.Helper()
	s, err := StartStore(context.Background(), fake, StoreOptions{
		MaxBodyBytes: maxBodyBytes,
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
		return s.Load().Responses.APIKey == "test-upstream-key-2"
	})

	result, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, nil, ptr("test-upstream-key-3"))
	if err != nil || !result.Changed {
		t.Fatalf("PUT 写回应存活: changed=%v err=%v", result.Changed, err)
	}
	eventually(t, "写回 synced", func() bool {
		return s.Persist().Status == PersistSynced && s.Persist().ResourceVersion == "3"
	})
}

func TestApplyIdenticalNoOp(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)

	sameURL := testFields()[SecretKeyUpstreamBaseURL]
	result, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, nil, nil)
	if err != nil || result.Changed || result.Snapshot.Generation != 1 {
		t.Fatalf("空 apply 应幂等: changed=%v gen=%d err=%v", result.Changed, result.Snapshot.Generation, err)
	}
	result, err = s.ApplyConfirmed(context.Background(), ProtocolResponses, &sameURL, nil)
	if err != nil || result.Changed || result.Snapshot.Generation != 1 {
		t.Fatalf("同值 apply 应幂等: changed=%v gen=%d err=%v", result.Changed, result.Snapshot.Generation, err)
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

	if _, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, ptr("http://relay.infra-prod.svc:8443"), nil); err == nil {
		t.Fatal("矩阵外端口应被拒绝")
	}
	data, rv, err := fake.Get(context.Background())
	if err != nil || rv != "1" || string(data.Fields[SecretKeyUpstreamBaseURL]) != testFields()[SecretKeyUpstreamBaseURL] {
		t.Fatal("拒绝后 Secret 不应改变")
	}
	if s.Load().Generation != 1 {
		t.Fatalf("全部被拒后 generation 不应推进: %d", s.Load().Generation)
	}

	direct := "https://api.example.com"
	result, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, ptr(direct), nil)
	if err != nil || !result.Changed || result.Snapshot.Generation != 2 {
		t.Fatalf("https 直连应接受: changed=%v gen=%d err=%v", result.Changed, result.Snapshot.Generation, err)
	}
	if got := s.Load().Responses.Origin.String(); got != direct {
		t.Fatalf("生效 origin: %q", got)
	}

	// 显式 :443 ≡ 裸 host：等价 PUT 幂等。Secret 写回语义（F3 精确化）：
	// 真变更触发的写回一律写规范形（上一步已把 Secret 收敛为裸 host），
	// 纯等价 PUT 不触发写回——Secret 保留原文（见 TestStartStoreExplicit443InMemory）。
	explicit443 := "https://api.example.com:443"
	result, err = s.ApplyConfirmed(context.Background(), ProtocolResponses, ptr(explicit443), nil)
	if err != nil || result.Changed || result.Snapshot.Generation != 2 {
		t.Fatalf("等价 :443 应幂等: changed=%v gen=%d err=%v", result.Changed, result.Snapshot.Generation, err)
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

	if got := s.Load().Responses.Origin.String(); got != "https://api.example.com" {
		t.Fatalf("内存应为规范形（裸 host）: %q", got)
	}
	if s.Load().Generation != 1 {
		t.Fatalf("初始 generation 应为 1（不为规范化增加）: %d", s.Load().Generation)
	}
	// 纯等价 PUT 幂等：不触发 Secret patch（rv 保持 1）
	if result, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, ptr("https://api.example.com:443"), nil); err != nil || result.Changed || result.Snapshot.Generation != 1 {
		t.Fatalf("等价 PUT 应幂等: changed=%v gen=%d err=%v", result.Changed, result.Snapshot.Generation, err)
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
	if _, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, ptr("https://api.example.com"), ptr("test-upstream-key-2")); err != nil {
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
	// 只记录变化的槽：改 chat 不应再输出未变的 responses 行。
	if _, err := s.ApplyConfirmed(context.Background(), ProtocolChat, ptr("https://chat.example.com"), ptr("test-chat-key-1")); err != nil {
		t.Fatal(err)
	}
	chatLine := "source=admin upstream=chat.example.com key=" + KeyFingerprint("test-chat-key-1") + " generation=4 protocol=chat"
	eventually(t, "chat 审计行落盘", func() bool { return strings.Contains(lb.String(), chatLine) })
	if strings.Contains(lb.String(), "generation=4 protocol=responses") {
		t.Errorf("未变化的 responses 槽不应记审计行:\n%s", lb.String())
	}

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

func TestWatchExternalPatchHotReload(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)

	fake.ExternalPatch(map[string]string{
		SecretKeyUpstreamAPIKey: "test-upstream-key-2",
		SecretKeyAdminToken:     "test-admin-token-2",
	})
	eventually(t, "外部 patch 热载", func() bool {
		return s.Load().Responses.APIKey == "test-upstream-key-2" && s.AdminToken() == "test-admin-token-2"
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
	if s.Load().Responses.Origin.String() != "http://upstream.infra-prod.svc:3000" || s.Load().Generation != 1 {
		t.Fatal("应保留 last-known-good")
	}

	// 恢复后自动重新 ready
	fake.ExternalPatch(map[string]string{SecretKeyUpstreamBaseURL: "http://upstream2.example:3000"})
	eventually(t, "恢复后重新 synced 且生效", func() bool {
		return s.Persist().Status == PersistSynced && s.Load().Responses.Origin.String() == "http://upstream2.example:3000"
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
	if s.Load() == nil || s.Load().Responses.APIKey != "test-upstream-key-1" {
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
	if result, _ := s.ApplyConfirmed(context.Background(), ProtocolResponses, nil, ptr("test-upstream-key-2")); !result.Changed {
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
			return s.Load().Responses.APIKey == tc.key && s.Load().Generation == want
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
		return s.Load().Responses.APIKey == "test-upstream-key-2" && s.Load().Generation == 2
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
	if _, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, nil, ptr("test-upstream-key-2")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "apply 写回完成", func() bool { return s.Persist().Status == PersistSynced })
	fake.ExternalPatch(map[string]string{SecretKeyUpstreamAPIKey: "test-upstream-key-3"})
	eventually(t, "外部后写获胜", func() bool {
		return s.Load().Responses.APIKey == "test-upstream-key-3" && s.Persist().ResourceVersion == "3"
	})
}

// 回归 PR #67 review 残留 S1：写回失败（persistence=failed）后，运维经
// kubectl patch 补写与当前内存 snapshot 一致的正确值——内容一致的合法事件
// 必须把 failed 收敛回 synced（旧实现只认 pending，failed 永不清除）。
func TestPatchFailureThenExternalConvergeRecoversSynced(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	fake.FailNextPatch(errors.New("transport failed"))
	s := startTestStore(t, fake)
	if _, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, nil, ptr("test-upstream-key-2")); err == nil {
		t.Fatal("unknown write must not succeed")
	}
	if s.Load().Responses.APIKey != "test-upstream-key-1" {
		t.Fatal("failed candidate must not publish")
	}
	fake.ExternalPatch(map[string]string{SecretKeyUpstreamAPIKey: "test-upstream-key-2"})
	eventually(t, "external persisted update is applied", func() bool {
		return s.Load().Responses.APIKey == "test-upstream-key-2" && s.Persist().Status == PersistSynced
	})
}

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
	eventually(t, "重连后事件生效", func() bool { return s.Load().Responses.APIKey == "test-upstream-key-2" })
}

// parseReconnectBackoffs 从日志提取「…，<duration> 后重连」的退避值。
// 日志打的是 backoff 变量本身（非墙钟测量），断言无调度噪声——loaded
// runner 上计时型断言会假失败（reload-catalog 晚重连用例的教训）。
func parseReconnectBackoffs(t *testing.T, logBuf *bytes.Buffer) []time.Duration {
	t.Helper()
	re := regexp.MustCompile(`，(\S+) 后重连`)
	var ds []time.Duration
	for _, line := range strings.Split(logBuf.String(), "\n") {
		m := re.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		d, err := time.ParseDuration(m[1])
		if err != nil {
			t.Fatalf("日志退避时长不可解析: %q", line)
		}
		ds = append(ds, d)
	}
	return ds
}

// 回归（#205 审阅，2026-09-27 live 实测 40-60min 一次常规 EOF 轮换）：健康
// watch 周期断开后 backoff 不回基——恢复延迟（= 配置热载不可观测窗口）随
// 进程年龄增长至 BackoffMax 封顶。修复语义：watch 周期健康存活 ≥ 当前退避
// 时回基（断开视为新故障）。旧代码第 4 次断开 ≥4.096ms（1.6^3×1ms 下限），
// 本用例在其下失败；新代码 4 次恒为基值 1ms（≤3ms 容差为解析余量）。
func TestRunWatchBackoffResetsAfterHealthyCycle(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	fake.SetWatchLifetime(30 * time.Millisecond) // 健康期恒 ≥ 退避上限 24ms
	var buf bytes.Buffer
	s, err := StartStore(context.Background(), fake, StoreOptions{
		Log:          log.New(&buf, "", 0),
		BackoffBase:  time.Millisecond,
		BackoffMax:   24 * time.Millisecond,
		PatchTimeout: 2 * time.Second,
		Matrix:       UpstreamMatrixPolicy{Permissive: true},
	})
	if err != nil {
		t.Fatalf("StartStore: %v", err)
	}
	defer s.Close()
	eventually(t, "5 轮 watch 轮换", func() bool { return fake.WatchCallCount() >= 5 })
	s.Close()

	ds := parseReconnectBackoffs(t, &buf)
	if len(ds) < 4 {
		t.Fatalf("至少应有 4 次断开日志, got %d: %v", len(ds), ds)
	}
	for i, d := range ds {
		if d > 3*time.Millisecond {
			t.Fatalf("健康轮换后第 %d 次断开退避 %v 未回基（应恒为基值 1ms）", i+1, d)
		}
	}
}

// 守卫：快速失败（存活 ≈ 0 < 当前退避）不得回基——无条件回基会把错误
// 循环退化成 base 热轮询。退避须单调增长（nextBackoff 每轮 ≥1.6× 前值，
// jitter 下限 0.8），第 4 次 ≥ 1.6^3×1ms = 4.096ms。
func TestRunWatchBackoffGrowsOnFastFail(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	fake.SetStickyWatchErr(io.EOF) // Watch 立即失败，健康期 ≈ 0
	var buf bytes.Buffer
	s, err := StartStore(context.Background(), fake, StoreOptions{
		Log:          log.New(&buf, "", 0),
		BackoffBase:  time.Millisecond,
		BackoffMax:   32 * time.Millisecond,
		PatchTimeout: 2 * time.Second,
		Matrix:       UpstreamMatrixPolicy{Permissive: true},
	})
	if err != nil {
		t.Fatalf("StartStore: %v", err)
	}
	defer s.Close()
	eventually(t, "5 次快速失败重连", func() bool { return fake.WatchCallCount() >= 5 })
	s.Close()

	ds := parseReconnectBackoffs(t, &buf)
	// barrier 与 Close 之间 fast-fail 循环可能多转一圈——只保证至少 4 条，
	// 语义断言（首条基值/单调/第 4 条 ≥4ms）对多余条目免疫。
	if len(ds) < 4 {
		t.Fatalf("至少应有 4 次断开日志, got %d: %v", len(ds), ds)
	}
	if ds[0] != time.Millisecond {
		t.Fatalf("首次退避应为基值 1ms, got %v", ds[0])
	}
	for i := 1; i < len(ds); i++ {
		if ds[i] < ds[i-1] {
			t.Fatalf("快速失败下退避须单调增长: %v", ds)
		}
	}
	if ds[3] < 4*time.Millisecond {
		t.Fatalf("第 4 次退避应 ≥4ms（1.6^3×1ms 下限，防止无条件回基退化热轮询）: %v", ds)
	}
}

func ptr[T any](v T) *T { return &v }

func TestTruncateStringUTF8Safe(t *testing.T) {
	// Short strings (<=200 bytes) remain unchanged.
	shortASCII := strings.Repeat("a", 200)
	if got := truncateString(shortASCII, 200); got != shortASCII {
		t.Fatalf("200-byte ASCII should stay unchanged, got len=%d", len(got))
	}
	shortCN := strings.Repeat("中", 66) // 198 bytes
	if got := truncateString(shortCN, 200); got != shortCN {
		t.Fatalf("198-byte Chinese should stay unchanged, got %q", got)
	}

	// Pure ASCII >200 bytes truncates at exact 200-byte prefix.
	longASCII := strings.Repeat("a", 250)
	if got := truncateString(longASCII, 200); got != strings.Repeat("a", 200)+"…" {
		t.Fatalf("long ASCII mismatch: len=%d", len(got))
	}

	// Chinese 3-byte runes across all 3 boundary alignments (+0, +1, +2 ASCII prefix bytes).
	for pad := 0; pad < 3; pad++ {
		input := strings.Repeat("x", pad) + strings.Repeat("汉", 80) // >240 bytes
		got := truncateErr(errors.New(input))
		if !utf8.ValidString(got) {
			t.Fatalf("pad=%d produced invalid UTF-8: %x", pad, got)
		}
		if !strings.HasSuffix(got, "…") {
			t.Fatalf("pad=%d missing ellipsis suffix: %q", pad, got)
		}
		prefix := strings.TrimSuffix(got, "…")
		if len(prefix) > 200 {
			t.Fatalf("pad=%d prefix exceeded 200 bytes: %d", pad, len(prefix))
		}
		if !strings.HasPrefix(input, prefix) {
			t.Fatalf("pad=%d truncated prefix does not match input prefix", pad)
		}
		// Remaining bytes before 200 must be strictly less than one 3-byte rune.
		if 200-len(prefix) >= 3 {
			t.Fatalf("pad=%d over-truncated: prefix len=%d", pad, len(prefix))
		}
	}

	// 4-byte emoji straddling the 200-byte boundary across all offsets.
	for prefixBytes := 196; prefixBytes <= 200; prefixBytes++ {
		input := strings.Repeat("a", prefixBytes) + "🔥tail"
		got := truncateString(input, 200)
		if !utf8.ValidString(got) {
			t.Fatalf("emoji prefixBytes=%d produced invalid UTF-8: %x", prefixBytes, got)
		}
		if !strings.HasSuffix(got, "…") {
			t.Fatalf("emoji prefixBytes=%d missing ellipsis suffix", prefixBytes)
		}
		prefix := strings.TrimSuffix(got, "…")
		if len(prefix) > 200 {
			t.Fatalf("emoji prefixBytes=%d exceeded 200 bytes: %d", prefixBytes, len(prefix))
		}
		wantEmoji := prefixBytes == 196
		if gotEmoji := strings.Contains(prefix, "🔥"); gotEmoji != wantEmoji {
			t.Fatalf("emoji prefixBytes=%d contains emoji=%v, want %v", prefixBytes, gotEmoji, wantEmoji)
		}
	}

	// Edge cases: n <= 0 and n smaller than first multi-byte rune.
	if got := truncateString("中文", 0); got != "…" {
		t.Fatalf("n=0 got %q, want …", got)
	}
	if got := truncateString("中文", -1); got != "…" {
		t.Fatalf("n=-1 got %q, want …", got)
	}
	if got := truncateString("中文", 1); got != "…" || !utf8.ValidString(got) {
		t.Fatalf("n=1 on 3-byte rune got %q", got)
	}
}
