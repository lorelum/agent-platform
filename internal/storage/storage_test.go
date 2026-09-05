package storage

import (
	"context"
	"path/filepath"
	"testing"
)

// 临时 DB（t.TempDir 自动清理），验证迁移 + CRUD。
func openTestStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("Open 测试 DB: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestOpenAndMigrate(t *testing.T) {
	s := openTestStore(t)
	if err := s.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	// 迁移应建好三张表
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('agents','sessions','skills')`).Scan(&n)
	if err != nil {
		t.Fatalf("查表: %v", err)
	}
	if n != 3 {
		t.Errorf("迁移后应有 agents/sessions/skills 三表, 实际 %d", n)
	}
}

func TestAgentCRUD(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// Create
	a := &Agent{ID: "ag-1", Name: "codex-worker-1", Framework: "codex", Status: "created", K8sWorker: "codex-worker-1"}
	if err := s.CreateAgent(ctx, a); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	// List
	agents, err := s.ListAgents(ctx)
	if err != nil {
		t.Fatalf("ListAgents: %v", err)
	}
	if len(agents) != 1 || agents[0].Name != "codex-worker-1" {
		t.Fatalf("ListAgents = %+v, want 1 条 codex-worker-1", agents)
	}

	// SetStatus
	if err := s.SetAgentStatus(ctx, "ag-1", "running"); err != nil {
		t.Fatalf("SetAgentStatus: %v", err)
	}
	agents, _ = s.ListAgents(ctx)
	if agents[0].Status != "running" {
		t.Errorf("状态更新后 = %q, want running", agents[0].Status)
	}

	// SetStatus 不存在应报错
	if err := s.SetAgentStatus(ctx, "ag-nope", "running"); err == nil {
		t.Error("更新不存在 agent 应报错, 却通过了")
	}
}

func TestMigrationIdempotent(t *testing.T) {
	// 重复 Open 同 DB 不应重复跑迁移报错
	dbPath := filepath.Join(t.TempDir(), "idem.db")
	s1, err := Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("首次 Open: %v", err)
	}
	s1.Close()
	s2, err := Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("二次 Open（幂等）: %v", err)
	}
	s2.Close()
}

func TestSessionLifecycle(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// 隐式登记 agent（session 外键依赖）
	if err := s.EnsureAgent(ctx, "ag-codex", "ag-codex", "codex"); err != nil {
		t.Fatalf("EnsureAgent: %v", err)
	}

	// Create → pending
	if err := s.CreateSession(ctx, &Session{ID: "s1", AgentID: "ag-codex", Status: "pending"}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// SetStatus running
	if err := s.SetSessionStatus(ctx, "s1", "running"); err != nil {
		t.Fatalf("SetSessionStatus: %v", err)
	}

	// SetThread
	if err := s.SetSessionThread(ctx, "s1", "thread-abc"); err != nil {
		t.Fatalf("SetSessionThread: %v", err)
	}

	// 最终 completed
	if err := s.SetSessionStatus(ctx, "s1", "completed"); err != nil {
		t.Fatalf("SetSessionStatus completed: %v", err)
	}

	// List 验证状态流转
	sessions, err := s.ListSessions(ctx)
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) != 1 {
		t.Fatalf("sessions = %d 条, want 1", len(sessions))
	}
	got := sessions[0]
	if got.Status != "completed" || got.ThreadID != "thread-abc" || got.AgentID != "ag-codex" {
		t.Errorf("session 状态 = %+v, want completed/thread-abc/ag-codex", got)
	}

	// EnsureAgent 幂等（重复调用不报错）
	if err := s.EnsureAgent(ctx, "ag-codex", "ag-codex", "codex"); err != nil {
		t.Errorf("EnsureAgent 幂等失败: %v", err)
	}
}
