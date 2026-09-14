// 会话列表（#114）：经 IPC session/list 透传 codex thread/list。
// TS 侧已完成最小投影（见 agent-runtime/src/handlers/threads.ts）——本文件
// 的结构体与该投影一一对应（IPC 两侧类型对齐真源），Go 侧不二次裁剪。
package session

import (
	"context"
	"encoding/json"
	"fmt"
)

// ThreadSummary 单条会话摘要（字段与 TS ThreadSummary 投影一一对应；
// 指针形态承载 null，status 为 codex 侧 opaque 对象原样透传）。
type ThreadSummary struct {
	ThreadID        string          `json:"threadId"`
	Name            *string         `json:"name"`
	Preview         *string         `json:"preview"`
	Model           *string         `json:"model"`
	ReasoningEffort *string         `json:"reasoningEffort"`
	CreatedAt       *int64          `json:"createdAt"`
	UpdatedAt       *int64          `json:"updatedAt"`
	Status          json.RawMessage `json:"status"`
}

// ThreadListResult 列表响应（含分页游标；到尾时 nextCursor 为 null）。
type ThreadListResult struct {
	Threads         []ThreadSummary `json:"threads"`
	NextCursor      *string         `json:"nextCursor"`
	BackwardsCursor *string         `json:"backwardsCursor"`
}

// ListThreads 列出容器的全部 codex 会话（rollout 磁盘全量——覆盖编排面与
// 手机通道等所有入口）。limit/cursor 为 app-server 原生分页参数的透传
// （零值 = 不带该参数）。
func (m *Manager) ListThreads(ctx context.Context, containerID string, limit int, cursor string) (ThreadListResult, error) {
	params := map[string]any{}
	if limit > 0 {
		params["limit"] = limit
	}
	if cursor != "" {
		params["cursor"] = cursor
	}
	raw, err := m.call(ctx, containerID, "session/list", params)
	if err != nil {
		return ThreadListResult{}, fmt.Errorf("session/list: %w", err)
	}
	var result ThreadListResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return ThreadListResult{}, fmt.Errorf("decode session/list result: %w", err)
	}
	return result, nil
}
