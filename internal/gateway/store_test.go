package gateway

import (
	"context"
	"errors"
	"strings"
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

func startTestStore(t *testing.T, fake *FakeSecretStore) *Store {
	t.Helper()
	s, err := StartStore(context.Background(), fake, StoreOptions{
		BackoffBase:  time.Millisecond,
		BackoffMax:   5 * time.Millisecond,
		PatchTimeout: 2 * time.Second,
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

func TestWatchEchoAndStaleEventsIgnored(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)

	// 自身写回的 echo（rv 相同、内容一致）不得再 bump generation
	changed, _, _ := s.Apply(context.Background(), nil, ptr("test-upstream-key-2"))
	if !changed {
		t.Fatal("首次应变更")
	}
	eventually(t, "写回完成", func() bool { return s.Persist().Status == PersistSynced })
	data, rv, _ := fake.Get(context.Background())
	fake.Emit(Event{Type: EventModified, RV: rv, Data: data})
	time.Sleep(50 * time.Millisecond)
	if s.Load().Generation != 2 {
		t.Fatalf("echo 不应递增 generation: %d", s.Load().Generation)
	}

	// 旧 rv 事件（外部并发写后被更新的写覆盖）必须忽略
	stale := NewFakeSecretStore(testFields())
	staleData, _, _ := stale.Get(context.Background())
	fake.Emit(Event{Type: EventModified, RV: "1", Data: staleData})
	time.Sleep(50 * time.Millisecond)
	if s.Load().UpstreamAPIKey != "test-upstream-key-2" || s.Load().Generation != 2 {
		t.Fatal("stale 事件不应生效")
	}
}

func TestLWWExternalWinsWhenWrittenLater(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)

	// admin apply 写入 rv2；随后外部写入 rv3 —— 最后写入 Secret 成功者获胜
	if _, _, err := s.Apply(context.Background(), nil, ptr("test-upstream-key-2")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "apply 写回完成", func() bool { return s.Persist().Status == PersistSynced })
	fake.ExternalPatch(map[string]string{SecretKeyUpstreamAPIKey: "test-upstream-key-3"})
	eventually(t, "外部后写获胜", func() bool { return s.Load().UpstreamAPIKey == "test-upstream-key-3" })
	if s.Persist().ResourceVersion != "3" {
		t.Fatalf("LWW 后 rv 应为 3: %+v", s.Persist())
	}
}

func TestBookmarkAdvancesCursorAndGatesStale(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)

	fake.Emit(Event{Type: EventBookmark, RV: "99"})
	eventually(t, "bookmark 推进游标", func() bool { return s.Persist().ResourceVersion == "99" })
	if s.Persist().Status != PersistSynced {
		t.Fatal("bookmark 不改变状态")
	}

	// rv 50 < 99 的事件不得生效（游标已越过）
	old, _, _ := NewFakeSecretStore(testFields()).Get(context.Background())
	fake.Emit(Event{Type: EventModified, RV: "50", Data: old})
	time.Sleep(50 * time.Millisecond)
	if s.Load().Generation != 1 {
		t.Fatal("游标之前的旧事件不应生效")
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
