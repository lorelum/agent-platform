// Package taskqueue 任务队列（编排面调度用）。
//
// ADR 0001 / AP-99 D5b：接口化——按"调度所需能力"定义（enqueue/delay/
// priority/retry/dead-letter），非按实现能给的定。V1 SQLite 轻量实现，
// P3/未来评估 river（Postgres）时换实现不换架构。
package taskqueue

import (
	"context"
	"time"
)

// Task 一个待调度任务。
type Task struct {
	ID         string    `json:"id"`
	Type       string    `json:"type"` // 任务类型（如 session.start / container.recycle）
	Payload    []byte    `json:"payload,omitempty"`
	Priority   int       `json:"priority"`             // 越大越先执行
	NotBefore  time.Time `json:"not_before,omitempty"` // 延迟执行（delay）
	MaxRetries int       `json:"max_retries"`
	Attempts   int       `json:"attempts"`
	CreatedAt  time.Time `json:"created_at"`
}

// Queue 任务队列接口（按调度能力定义，不绑实现）。
type Queue interface {
	// Enqueue 提交任务。
	Enqueue(ctx context.Context, t *Task) error
	// Dequeue 取一个到期可执行任务（阻塞等待或返回空）。
	// done=true 表示任务成功（出队）；失败重试经 Retry。
	Dequeue(ctx context.Context) (*Task, error)
	// Ack 确认任务完成（出队删除）。
	Ack(ctx context.Context, id string) error
	// Retry 任务失败重试（attempts+1；超 MaxRetries 进 dead-letter）。
	Retry(ctx context.Context, id string) error
	// Len 待执行任务数（含延迟未到期）。
	Len(ctx context.Context) (int, error)
}
