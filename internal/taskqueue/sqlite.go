// SQLite 轻量实现（V1）。真实可靠队列（跨进程/高并发）P3 评估 river。
package taskqueue

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// SQLiteQueue 基于 SQLite 的队列实现（V1 轻量，单写者够用）。
type SQLiteQueue struct {
	db *sql.DB
}

// NewSQLite 建 SQLite 队列（复用 storage 同库或独立）。
func NewSQLite(db *sql.DB) (*SQLiteQueue, error) {
	if _, err := db.ExecContext(context.Background(), `
		CREATE TABLE IF NOT EXISTS taskqueue (
			id         TEXT PRIMARY KEY,
			type       TEXT NOT NULL,
			payload    BLOB,
			priority   INTEGER NOT NULL DEFAULT 0,
			not_before TEXT NOT NULL,          -- RFC3339；延迟任务未到期不可取
			max_retries INTEGER NOT NULL DEFAULT 3,
			attempts   INTEGER NOT NULL DEFAULT 0,
			status     TEXT NOT NULL DEFAULT 'pending', -- pending|done|dead
			created_at TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_taskqueue_dequeue
			ON taskqueue(status, not_before, priority DESC);
	`); err != nil {
		return nil, fmt.Errorf("init taskqueue table: %w", err)
	}
	return &SQLiteQueue{db: db}, nil
}

func (q *SQLiteQueue) Enqueue(ctx context.Context, t *Task) error {
	nb := t.NotBefore.UTC().Format(time.RFC3339)
	if t.NotBefore.IsZero() {
		nb = time.Now().UTC().Format(time.RFC3339)
	}
	_, err := q.db.ExecContext(ctx, `
		INSERT INTO taskqueue (id, type, payload, priority, not_before, max_retries, attempts, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.Type, t.Payload, t.Priority, nb, t.MaxRetries, t.Attempts,
		t.CreatedAt.UTC().Format(time.RFC3339))
	if err != nil {
		return fmt.Errorf("enqueue: %w", err)
	}
	return nil
}

func (q *SQLiteQueue) Dequeue(ctx context.Context) (*Task, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	// 取最高优先级的到期 pending 任务
	var t Task
	var nb, ca string
	err := q.db.QueryRowContext(ctx, `
		SELECT id, type, COALESCE(payload,''), priority, not_before, max_retries, attempts, created_at
		FROM taskqueue
		WHERE status = 'pending' AND not_before <= ?
		ORDER BY priority DESC, created_at ASC
		LIMIT 1`, now).Scan(&t.ID, &t.Type, &t.Payload, &t.Priority, &nb, &t.MaxRetries, &t.Attempts, &ca)
	if err == sql.ErrNoRows {
		return nil, nil // 无到期任务
	}
	if err != nil {
		return nil, fmt.Errorf("dequeue: %w", err)
	}
	// SQLite 时间存 string——Scan 后手动解析
	if parsed, err := time.Parse(time.RFC3339, nb); err == nil {
		t.NotBefore = parsed
	}
	if parsed, err := time.Parse(time.RFC3339, ca); err == nil {
		t.CreatedAt = parsed
	}
	return &t, nil
}

func (q *SQLiteQueue) Ack(ctx context.Context, id string) error {
	res, err := q.db.ExecContext(ctx,
		`UPDATE taskqueue SET status = 'done' WHERE id = ? AND status != 'done'`, id)
	if err != nil {
		return fmt.Errorf("ack: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("task %s 不存在或已完成", id)
	}
	return nil
}

func (q *SQLiteQueue) Retry(ctx context.Context, id string) error {
	res, err := q.db.ExecContext(ctx, `
		UPDATE taskqueue
		SET attempts = attempts + 1,
		    status = CASE WHEN attempts + 1 > max_retries THEN 'dead' ELSE 'pending' END,
		    not_before = ?
		WHERE id = ? AND status != 'done'`,
		time.Now().Add(2*time.Second).UTC().Format(time.RFC3339), id) // 简单退避 2s
	if err != nil {
		return fmt.Errorf("retry: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("task %s 不存在或已完成", id)
	}
	return nil
}

func (q *SQLiteQueue) Len(ctx context.Context) (int, error) {
	var n int
	if err := q.db.QueryRowContext(ctx,
		`SELECT count(*) FROM taskqueue WHERE status = 'pending'`).Scan(&n); err != nil {
		return 0, fmt.Errorf("len: %w", err)
	}
	return n, nil
}
