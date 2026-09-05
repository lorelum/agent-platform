package taskqueue

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func openTestQueue(t *testing.T) *SQLiteQueue {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "q.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	q, err := NewSQLite(db)
	if err != nil {
		t.Fatalf("NewSQLite: %v", err)
	}
	return q
}

func TestEnqueueDequeueAck(t *testing.T) {
	q := openTestQueue(t)
	ctx := context.Background()

	if err := q.Enqueue(ctx, &Task{ID: "t1", Type: "test", Payload: []byte(`{"x":1}`), Priority: 5}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	n, _ := q.Len(ctx)
	if n != 1 {
		t.Errorf("len = %d, want 1", n)
	}

	task, err := q.Dequeue(ctx)
	if err != nil || task == nil {
		t.Fatalf("dequeue: %v (task=%v)", err, task)
	}
	if task.ID != "t1" || string(task.Payload) != `{"x":1}` {
		t.Errorf("task = %+v, want t1 + payload", task)
	}

	if err := q.Ack(ctx, "t1"); err != nil {
		t.Fatalf("ack: %v", err)
	}
	n, _ = q.Len(ctx)
	if n != 0 {
		t.Errorf("ack 后 len = %d, want 0", n)
	}
}

func TestPriorityOrder(t *testing.T) {
	q := openTestQueue(t)
	ctx := context.Background()
	// 低优先级先入，高优先级后入——dequeue 应取高优先级
	q.Enqueue(ctx, &Task{ID: "low", Type: "t", Priority: 1})
	q.Enqueue(ctx, &Task{ID: "high", Type: "t", Priority: 9})

	task, _ := q.Dequeue(ctx)
	if task.ID != "high" {
		t.Errorf("dequeue = %s, want high（优先级高先取）", task.ID)
	}
}

func TestDelayNotBefore(t *testing.T) {
	q := openTestQueue(t)
	ctx := context.Background()
	// 延迟 1h 的任务未到期——dequeue 应拿不到
	q.Enqueue(ctx, &Task{ID: "later", Type: "t", NotBefore: time.Now().Add(time.Hour)})
	task, err := q.Dequeue(ctx)
	if err != nil || task != nil {
		t.Errorf("延迟任务未到期应 dequeue 空, got task=%v err=%v", task, err)
	}
}

func TestRetryToDead(t *testing.T) {
	q := openTestQueue(t)
	ctx := context.Background()
	q.Enqueue(ctx, &Task{ID: "r1", Type: "t", MaxRetries: 2})

	// 重试 2 次（attempts 1,2）→ 未超限回 pending
	q.Retry(ctx, "r1")
	q.Retry(ctx, "r1")
	// 第 3 次超 max_retries → dead
	if err := q.Retry(ctx, "r1"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	// dead 任务不再 dequeue
	task, _ := q.Dequeue(ctx)
	if task != nil {
		t.Errorf("dead 任务不应被 dequeue, got %s", task.ID)
	}
}
