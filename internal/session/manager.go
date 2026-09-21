// Package session 会话编排（Go 编排面侧）。
//
// ADR 0001：Go session = 调度单元（authoritative 在 Go，SQLite 持久）；
// TS session = codex thread（内容在 TS）。本包负责：经 runtime 发 session/start、
// 收 session.* 事件、更新 storage sessions 表状态机。
package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/lorelum/agent-platform/internal/runtime"
	"github.com/lorelum/agent-platform/internal/storage"
)

// Manager 会话编排：依赖 runtime（TS 子进程）+ storage（状态持久）。
type runtimeClient interface {
	Call(context.Context, string, any) (json.RawMessage, error)
	On(string, runtime.EventHandler)
}

// containerCaller 按容器路由 IPC 调用（tcp 部署态：runtime.Manager——
// containerId → 连接 handle）。stdio 本地态不经此接口（单进程，行为不变）。
type containerCaller interface {
	Call(ctx context.Context, containerID, method string, params any) (json.RawMessage, error)
}

type Manager struct {
	rt     runtimeClient
	router containerCaller // tcp 装配（SetRouter）；nil = stdio 本地 handle
	store  *storage.Store
	logger *slog.Logger
}

// NewManager 创建会话管理器。
func NewManager(rt runtimeClient, store *storage.Store, logger *slog.Logger) *Manager {
	return &Manager{rt: rt, store: store, logger: logger}
}

// SetRouter 装配容器路由（tcp 部署态；stdio 不调用——shim 指向本地 handle）。
func (m *Manager) SetRouter(c containerCaller) { m.router = c }

// call 容器路由调用：tcp → router（containerId 定向）；stdio → 本地 runtime。
func (m *Manager) call(ctx context.Context, containerID, method string, params any) (json.RawMessage, error) {
	if m.router != nil {
		return m.router.Call(ctx, containerID, method, params)
	}
	return m.rt.Call(ctx, method, params)
}

// StartParams 发起会话的参数（对齐 IPC session/start）。
type StartParams struct {
	Agent string `json:"agent"`
	Cwd   string `json:"cwd,omitempty"`
	Model string `json:"model,omitempty"`
	Input string `json:"input"`
}

// Start 经 IPC 发起 codex 会话；事件异步流回（subscribeEvents 里处理）。
func (m *Manager) Start(ctx context.Context, p StartParams) (string, error) {
	sessionID := fmt.Sprintf("sess-%d", time.Now().UnixNano())

	// 会话入口的容器校验：已登记容器只校验 framework——name 是创建时自由
	// 命名的用户字段，拿 id 当 name 对拍会把所有显式创建（name≠id）的容器
	// 挡在会话外（live #117 发现）；未登记才隐式登记（id 即 name 旧约定）。
	if existing, err := m.store.GetContainer(ctx, p.Agent); err == nil {
		if existing.Framework != "codex" {
			return "", fmt.Errorf("ensure container %s: %w", p.Agent, storage.ErrConflict)
		}
	} else if errors.Is(err, storage.ErrNotFound) {
		if err := m.store.EnsureContainer(ctx, p.Agent, p.Agent, "codex"); err != nil {
			return "", fmt.Errorf("ensure container: %w", err)
		}
	} else {
		return "", fmt.Errorf("ensure container lookup: %w", err)
	}

	// 落 storage（pending）
	if err := m.store.CreateSession(ctx, &storage.Session{
		ID:          sessionID,
		ContainerID: p.Agent,
		Status:      "pending",
		Model:       p.Model,
	}); err != nil {
		return "", fmt.Errorf("create session: %w", err)
	}

	// 经 IPC 发 session/start（TS 起 codex，事件异步回；tcp 按容器路由）
	_, err := m.call(ctx, p.Agent, "session/start", map[string]any{
		"sessionId": sessionID,
		"cwd":       p.Cwd,
		"model":     p.Model,
		"input":     p.Input,
	})
	if err != nil {
		// 发起失败 → 标 failed 并写 closed_at；清理不复用已取消的调用上下文。
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if closeErr := m.store.CloseSession(closeCtx, sessionID, "failed"); closeErr != nil {
			m.logger.Error("close failed session", "session", sessionID, "err", closeErr)
			return "", fmt.Errorf("session/start: %w (close session: %v)", err, closeErr)
		}
		return "", fmt.Errorf("session/start: %w", err)
	}

	// 标 running（TS 已接受，会话在跑）
	if err := m.store.SetSessionStatus(ctx, sessionID, "running"); err != nil {
		m.logger.Warn("set session running", "session", sessionID, "err", err)
	}
	return sessionID, nil
}

// HandleEvent 处理 TS 事件（订阅方回调；更新状态机）。
func (m *Manager) HandleEvent(evt runtime.Event) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 解析公共字段
	var p struct {
		SessionID string `json:"sessionId"`
		ThreadID  string `json:"threadId"`
		Status    string `json:"status"`
		Delta     string `json:"delta"`
		Error     *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(evt.Params, &p); err != nil {
		m.logger.Warn("invalid runtime event", "method", evt.Method, "err", err)
		return
	}

	switch evt.Method {
	case "session.started":
		// 记 threadId（供 resume）
		if p.ThreadID != "" && p.SessionID != "" {
			if err := m.store.SetSessionThread(ctx, p.SessionID, p.ThreadID); err != nil {
				m.logger.Warn("set thread", "session", p.SessionID, "err", err)
			}
		}
	case "item.delta":
		// 流增量——P1.5 先落日志（前端流展示是后续功能单元）
		m.logger.Debug("session delta", "session", p.SessionID, "delta", p.Delta)
	case "session.ended":
		if p.SessionID != "" {
			status := p.Status
			if status == "" {
				status = "completed"
			}
			if err := m.store.CloseSession(ctx, p.SessionID, status); err != nil {
				m.logger.Warn("close session ended", "session", p.SessionID, "err", err)
			}
		}
	case "session.error":
		if p.SessionID != "" {
			if err := m.store.CloseSession(ctx, p.SessionID, "failed"); err != nil {
				m.logger.Warn("close failed session", "session", p.SessionID, "err", err)
			}
			msg, code := "unknown", ""
			if p.Error != nil {
				msg, code = p.Error.Message, p.Error.Code
			}
			// 分类记录（#187 期1）：枚举外/缺失 code fail-closed 按 terminal
			// 处理并保留原码。行为不变（仍 CloseSession failed）——unknown
			// 挂起 / retriable 重试是期 2/3 的状态机边界。
			effective, raw := classifySessionError(code)
			attrs := []any{"session", p.SessionID, "err", msg, "code", effective}
			if raw != "" {
				attrs = append(attrs, "code_raw", raw)
			}
			m.logger.Error("session error", attrs...)
		}
	}
}

// HandleContainerEvent tcp 部署态事件入口（runtime.Manager.OnEvent 的
// containerID 标签分发点）：状态机按 sessionId 全局路由——storage 是唯一
// 会话登记处，containerID 标签供后续 per-container 消费（如通道 × 会话
// 交叉观测），当前不参与路由决策。
func (m *Manager) HandleContainerEvent(_ string, evt runtime.Event) {
	m.HandleEvent(evt)
}

// Subscribe 订阅 TS runtime 事件并交给 HandleEvent（stdio 本地形态）。
func (m *Manager) Subscribe() {
	m.rt.On("session.started", m.HandleEvent)
	m.rt.On("item.delta", m.HandleEvent)
	m.rt.On("session.ended", m.HandleEvent)
	m.rt.On("session.error", m.HandleEvent)
}

// session.error 错误码封闭枚举（ipc.schema.json eventParams.error.code，
// #187 期1）。upstream_*=网关数据面错误码透传；retriable=确定未受理的瞬时
// 失败（期 1 TS 侧无发射点）；unknown=结果未知（reconcile 对账收敛/启动异常
// ——可能已计费/已触发工具副作用）；terminal=确定失败。
const (
	errCodeUpstreamTimeout     = "upstream_timeout"
	errCodeUpstreamUnavailable = "upstream_unavailable"
	errCodeRetriable           = "retriable"
	errCodeUnknown             = "unknown"
	errCodeTerminal            = "terminal"
)

// classifySessionError 把 IPC 错误码收敛到封闭枚举：枚举外/缺失（含旧版 TS
// 只发 message 的跨版本共存窗口——worker 与 CP 可能短暂不同版）fail-closed
// 按 terminal 处理；raw 返回非空原码供日志保留（空 = 缺失或本就是枚举值）。
func classifySessionError(code string) (effective, raw string) {
	switch code {
	case errCodeUpstreamTimeout, errCodeUpstreamUnavailable, errCodeRetriable, errCodeUnknown, errCodeTerminal:
		return code, ""
	default:
		return errCodeTerminal, code
	}
}
