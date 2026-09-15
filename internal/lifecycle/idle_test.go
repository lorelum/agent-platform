package lifecycle

// #117 idle 评估器测试：默认 off（NULL 跳过）/ 配置回收 / 阻塞审计
// {field,tick} / 豁免与非 running 跳过。快照源用 fake（lifecycle 不 import runtime）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/storage"

	_ "modernc.org/sqlite"
)

type fakeActivitySource struct {
	snapshot ActivitySnapshot
	err      error
	calls    int
}

func (f *fakeActivitySource) ActivitySnapshot(context.Context, string) (ActivitySnapshot, error) {
	f.calls++
	if f.err != nil {
		return ActivitySnapshot{}, f.err
	}
	return f.snapshot, nil
}

// newIdleEvaluator 返回评估器 + store + 真删除计数 + 审计查询闭包（复用既有
// 测试的直连 SQL 模式）。
func newIdleEvaluator(t *testing.T, source ActivitySource) (*IdleEvaluator, *storage.Store, *fakeOperator, func(action, target string) int) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "idle.db")
	s, err := storage.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	op := &fakeOperator{}
	creator := NewCreator(s, op, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	e := NewIdleEvaluator(creator, source, nil)
	// 测试时钟：手动推进（窗口判定只依赖 now）
	e.now = func() time.Time { return idleTestNow }
	auditDB, err := sql.Open("sqlite", dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = auditDB.Close() })
	count := func(action, target string) int {
		var n int
		if err := auditDB.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action = ? AND target = ?`, action, target).Scan(&n); err != nil {
			t.Fatalf("query audit %s: %v", action, err)
		}
		return n
	}
	return e, s, op, count
}

var idleTestNow = time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)

func idleCreate(t *testing.T, store *storage.Store, id, status string, policy *storage.IdlePolicy) {
	t.Helper()
	if err := store.CreateContainer(context.Background(), &storage.Container{ID: id, Name: id, Framework: "codex", Status: status}); err != nil {
		t.Fatal(err)
	}
	if policy != nil {
		if err := store.SetIdlePolicy(context.Background(), id, *policy); err != nil {
			t.Fatal(err)
		}
	}
}

// TestIdlePolicyNullMeansOff 未配置策略（列 NULL）绝不进入评估——存量容器
// 不会 30 分钟后被意外回收（默认 off 拍板）。
func TestIdlePolicyNullMeansOff(t *testing.T) {
	source := &fakeActivitySource{snapshot: ActivitySnapshot{Turns: intPtr(0), ChannelState: "healthy"}}
	e, store, _, _ := newIdleEvaluator(t, source)
	idleCreate(t, store, "ctr-off", "running", nil)

	if err := e.EvaluateOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if source.calls != 0 {
		t.Fatalf("未配置策略不应拉取快照，calls=%d", source.calls)
	}
	got, err := store.GetContainer(context.Background(), "ctr-off")
	if err != nil || got.Status != "running" {
		t.Fatalf("未配置策略不得释放，got=%+v err=%v", got, err)
	}
}

// TestIdleWindowReleasesAfterContinuousIdle 连续全闲达窗口 → Release（Scale 0）。
func TestIdleWindowReleasesAfterContinuousIdle(t *testing.T) {
	source := &fakeActivitySource{snapshot: ActivitySnapshot{Turns: intPtr(0), ChannelState: "healthy"}}
	e, store, op, audit := newIdleEvaluator(t, source)
	idleCreate(t, store, "ctr-idle", "running", &storage.IdlePolicy{IdleForMinutes: 30})

	// 首 tick：记窗口起点，不释放
	if err := e.EvaluateOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.GetContainer(context.Background(), "ctr-idle"); got.Status != "running" {
		t.Fatalf("窗口未满不得释放，status=%s", got.Status)
	}

	// 推进时钟 29 分钟：仍未满
	e.now = func() time.Time { return idleTestNow.Add(29 * time.Minute) }
	if err := e.EvaluateOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.GetContainer(context.Background(), "ctr-idle"); got.Status != "running" {
		t.Fatalf("29/30 分钟不得释放，status=%s", got.Status)
	}

	// 推进至 30 分钟：触发
	e.now = func() time.Time { return idleTestNow.Add(30 * time.Minute) }
	if err := e.EvaluateOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetContainer(context.Background(), "ctr-idle")
	if err != nil || got.Status != "released" {
		t.Fatalf("连续 30 分钟全闲应释放，got=%+v err=%v", got, err)
	}
	if calls, to, _ := op.scaleStats(); calls != 1 || to != 0 {
		t.Fatalf("idle 释放 Scale(0) 期望恰一次，got calls=%d to=%d", calls, to)
	}
	if n := audit("container.idle.triggered", "container:ctr-idle"); n != 1 {
		t.Fatalf("triggered 审计=%d", n)
	}
}

// TestIdleUnknownTurnsBlocksRelease turns unknown（nil）= 无法证明全闲 →
// 阻塞审计 {field:"turns"}，永不释放。
func TestIdleUnknownTurnsBlocksRelease(t *testing.T) {
	source := &fakeActivitySource{snapshot: ActivitySnapshot{Turns: nil, ChannelState: "healthy"}}
	e, store, _, audit := newIdleEvaluator(t, source)
	idleCreate(t, store, "ctr-unknown", "running", &storage.IdlePolicy{IdleForMinutes: 1})

	for i := 0; i < 3; i++ {
		if err := e.EvaluateOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	e.now = func() time.Time { return idleTestNow.Add(10 * time.Minute) }
	if err := e.EvaluateOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetContainer(context.Background(), "ctr-unknown")
	if err != nil || got.Status != "running" {
		t.Fatalf("unknown 不得释放，got=%+v err=%v", got, err)
	}
	// 阻塞审计连续计数（tick 递增）
	if n := audit("container.idle.blocked", "container:ctr-unknown"); n != 4 {
		t.Fatalf("blocked 审计=%d，每 tick 一条", n)
	}
}

// TestIdleUnhealthyChannelBlocks channelState≠healthy 同样阻塞（字段可观测）。
func TestIdleUnhealthyChannelBlocksRelease(t *testing.T) {
	source := &fakeActivitySource{snapshot: ActivitySnapshot{Turns: intPtr(0), ChannelState: "reconnecting"}}
	e, store, _, _ := newIdleEvaluator(t, source)
	idleCreate(t, store, "ctr-recon", "running", &storage.IdlePolicy{IdleForMinutes: 1})

	if err := e.EvaluateOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.now = func() time.Time { return idleTestNow.Add(5 * time.Minute) }
	if err := e.EvaluateOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, _ := store.GetContainer(context.Background(), "ctr-recon")
	if got.Status != "running" {
		t.Fatalf("通道非 healthy 不得释放，status=%s", got.Status)
	}
}

// TestIdleSourceErrorFailsClosed 快照源失败按阻塞处理（fail-closed，不释放）。
func TestIdleSourceErrorFailsClosed(t *testing.T) {
	source := &fakeActivitySource{err: errors.New("ipc down")}
	e, store, _, audit := newIdleEvaluator(t, source)
	idleCreate(t, store, "ctr-src", "running", &storage.IdlePolicy{IdleForMinutes: 1})

	e.now = func() time.Time { return idleTestNow.Add(5 * time.Minute) }
	if err := e.EvaluateOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.GetContainer(context.Background(), "ctr-src"); got.Status != "running" {
		t.Fatalf("源失败不得释放，status=%s", got.Status)
	}
	if n := audit("container.idle.blocked", "container:ctr-src"); n != 1 {
		t.Fatalf("blocked 审计=%d", n)
	}
}

// TestIdleExemptAndNonRunningSkipped 豁免与非 running 容器不进入评估。
func TestIdleExemptAndNonRunningSkipped(t *testing.T) {
	source := &fakeActivitySource{snapshot: ActivitySnapshot{Turns: intPtr(0), ChannelState: "healthy"}}
	e, store, _, _ := newIdleEvaluator(t, source)
	idleCreate(t, store, "ctr-exempt", "running", &storage.IdlePolicy{Exempt: true, IdleForMinutes: 1})
	idleCreate(t, store, "ctr-failed", "failed", &storage.IdlePolicy{IdleForMinutes: 1})

	e.now = func() time.Time { return idleTestNow.Add(60 * time.Minute) }
	if err := e.EvaluateOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"ctr-exempt", "ctr-failed"} {
		got, err := store.GetContainer(context.Background(), id)
		if err != nil || got.Status == "released" {
			t.Fatalf("%s 不应被释放，got=%+v err=%v", id, got, err)
		}
	}
	// 豁免/非 running 都在拉快照前跳过——快照源零调用
	if source.calls != 0 {
		t.Fatalf("豁免与非 running 不应拉取快照，calls=%d", source.calls)
	}
}

// TestIdleBlockedResetsWindow 阻塞后转全闲：窗口从零重计（不累计旧观测）。
// 阶段一的活跃期（turns=1）同时断言零 blocked 审计（#126：活跃不属可观测
// 性缺口，不审计——修复前以 field:"" 入审计）。
func TestIdleBlockedResetsWindow(t *testing.T) {
	source := &fakeActivitySource{}
	e, store, _, audit := newIdleEvaluator(t, source)
	idleCreate(t, store, "ctr-reset", "running", &storage.IdlePolicy{IdleForMinutes: 10})

	// 阶段一：活跃（turns=1）25 分钟
	source.snapshot = ActivitySnapshot{Turns: intPtr(1), ChannelState: "healthy"}
	for i := 0; i < 3; i++ {
		if err := e.EvaluateOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := audit("container.idle.blocked", "container:ctr-reset"); n != 0 {
		t.Fatalf("活跃（turns=1）不应产生 blocked 审计，n=%d", n)
	}
	// 阶段二：转全闲 9 分钟（< 10 窗口）——若窗口未重置会误触发
	source.snapshot = ActivitySnapshot{Turns: intPtr(0), ChannelState: "healthy"}
	e.now = func() time.Time { return idleTestNow.Add(34 * time.Minute) }
	if err := e.EvaluateOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.GetContainer(context.Background(), "ctr-reset"); got.Status != "running" {
		t.Fatalf("窗口起点应从转全闲重计，status=%s", got.Status)
	}
	// 满 10 分钟后释放
	e.now = func() time.Time { return idleTestNow.Add(45 * time.Minute) }
	if err := e.EvaluateOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.GetContainer(context.Background(), "ctr-reset"); got.Status != "released" {
		t.Fatalf("重计后满窗应释放，status=%s", got.Status)
	}
}

// TestActivitySnapshotIdle 三态判定：unknown / 非 healthy 通道 / 全闲。
func TestActivitySnapshotIdle(t *testing.T) {
	turns := 3
	cases := []struct {
		name    string
		snap    ActivitySnapshot
		idle    bool
		blocked string
	}{
		{"turns unknown", ActivitySnapshot{Turns: nil, ChannelState: "healthy"}, false, "turns"},
		{"channel unhealthy", ActivitySnapshot{Turns: &turns, ChannelState: "unavailable"}, false, "channelState"},
		{"turns active", ActivitySnapshot{Turns: &turns, ChannelState: "healthy"}, false, ""},
		{"fully idle", ActivitySnapshot{Turns: intPtr(0), ChannelState: "healthy"}, true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idle, field := tc.snap.Idle()
			if idle != tc.idle || field != tc.blocked {
				t.Fatalf("Idle()=%v,%q want %v,%q", idle, field, tc.idle, tc.blocked)
			}
		})
	}
	// JSON 形状：turns null = unknown（契约面）
	raw, err := json.Marshal(ActivitySnapshot{Turns: nil, ChannelState: "healthy"})
	if err != nil || string(raw) != `{"turns":null,"channelState":"healthy"}` {
		t.Fatalf("marshal=%s err=%v", raw, err)
	}
}

func intPtr(n int) *int { return &n }
