// Package storage 控制面元数据持久化（SQLite，modernc 纯 Go 无 cgo）。
//
// ADR 0001：只存控制面元数据（agent/session/skill，读多写少）；真实 agent
// 状态在 k8s（Pod 是 source of truth）；任务队列不在此（P3 接口化）。
// 迁移用 goose（schemaVersion 语义对齐 ADR 0007）。
package storage

import (
	"context"
	"database/sql"
	"embed"
	"fmt"

	"github.com/pressly/goose/v3"

	_ "modernc.org/sqlite" // 纯 Go driver，无 cgo
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Store 控制面元数据存储。
type Store struct {
	db *sql.DB
}

// Open 打开（或创建）SQLite 存储并跑迁移。
func Open(ctx context.Context, path string) (*Store, error) {
	// modernc driver 名 "sqlite"；DSN 加 _pragma 保证并发安全（WAL）
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	// goose 迁移（embedded migrations）
	goose.SetBaseFS(migrationsFS)
	if err := goose.SetDialect("sqlite"); err != nil {
		db.Close()
		return nil, fmt.Errorf("goose dialect: %w", err)
	}
	if err := goose.Up(db, "migrations"); err != nil {
		db.Close()
		return nil, fmt.Errorf("goose up: %w", err)
	}

	return &Store{db: db}, nil
}

// Close 关闭存储。
func (s *Store) Close() error { return s.db.Close() }

// Ping 健康检查。
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// ---- Agent CRUD（最小集，P1 骨架）----

// Agent 控制面登记的 agent 元数据。
type Agent struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Framework string `json:"framework"` // codex / opencode / pi
	Status    string `json:"status"`    // created|running|stopped|recycled
	K8sWorker string `json:"k8s_worker,omitempty"`
}

// CreateAgent 登记一个 agent。
func (s *Store) CreateAgent(ctx context.Context, a *Agent) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO agents (id, name, framework, status, k8s_worker) VALUES (?, ?, ?, ?, ?)`,
		a.ID, a.Name, a.Framework, a.Status, a.K8sWorker)
	if err != nil {
		return fmt.Errorf("insert agent: %w", err)
	}
	return nil
}

// ListAgents 列出全部 agent。
func (s *Store) ListAgents(ctx context.Context) ([]Agent, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, framework, status, COALESCE(k8s_worker,'') FROM agents ORDER BY created_at`)
	if err != nil {
		return nil, fmt.Errorf("list agents: %w", err)
	}
	defer rows.Close()

	var agents []Agent
	for rows.Next() {
		var a Agent
		if err := rows.Scan(&a.ID, &a.Name, &a.Framework, &a.Status, &a.K8sWorker); err != nil {
			return nil, fmt.Errorf("scan agent: %w", err)
		}
		agents = append(agents, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows: %w", err)
	}
	if agents == nil {
		agents = []Agent{} // 空列表序列化成 [] 而非 null
	}
	return agents, nil
}

// SetAgentStatus 更新 agent 状态。
func (s *Store) SetAgentStatus(ctx context.Context, id, status string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE agents SET status = ?, updated_at = datetime('now') WHERE id = ?`, status, id)
	if err != nil {
		return fmt.Errorf("update agent status: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("agent %s 不存在", id)
	}
	return nil
}
