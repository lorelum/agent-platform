package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/runtime"
	"github.com/lorelum/agent-platform/internal/storage"
)

type fakeRuntime struct {
	callFn   func(context.Context, string, any) (json.RawMessage, error)
	handlers map[string]runtime.EventHandler
}

func (f *fakeRuntime) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if f.callFn != nil {
		return f.callFn(ctx, method, params)
	}
	return json.RawMessage(`{}`), nil
}

func (f *fakeRuntime) On(method string, handler runtime.EventHandler) {
	if f.handlers == nil {
		f.handlers = make(map[string]runtime.EventHandler)
	}
	f.handlers[method] = handler
}

func newSessionTestManager(t *testing.T, rt runtimeClient) (*Manager, *storage.Store) {
	t.Helper()
	store, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return NewManager(rt, store, logger), store
}

func TestStartPersistsModel(t *testing.T) {
	manager, store := newSessionTestManager(t, &fakeRuntime{})
	sessionID, err := manager.Start(context.Background(), StartParams{
		Agent: "agent-1",
		Model: "gpt-test",
		Input: "hello",
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	sess, err := store.GetSession(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if sess.Model != "gpt-test" {
		t.Fatalf("model=%q, want %q", sess.Model, "gpt-test")
	}
}

func TestStartFailureClosesSession(t *testing.T) {
	startErr := errors.New("runtime unavailable")
	var startedID string
	manager, store := newSessionTestManager(t, &fakeRuntime{
		callFn: func(_ context.Context, method string, params any) (json.RawMessage, error) {
			if method == "session/start" {
				if m, ok := params.(map[string]any); ok {
					if id, ok := m["sessionId"].(string); ok {
						startedID = id
					}
				}
			}
			return nil, startErr
		},
	})
	if _, err := manager.Start(context.Background(), StartParams{Agent: "agent-1", Input: "hello"}); !errors.Is(err, startErr) {
		t.Fatalf("start err=%v, want wrapped runtime error", err)
	}
	if startedID == "" {
		t.Fatal("fake 未捕获 sessionId")
	}
	sess, err := store.GetSession(context.Background(), startedID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if sess.Status != "failed" || sess.ClosedAt == "" {
		t.Fatalf("failed session=%+v", sess)
	}
}

func TestHandleEventClosesTerminalSessions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		status string
	}{
		{name: "ended", method: "session.ended", status: "completed"},
		{name: "error", method: "session.error", status: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, store := newSessionTestManager(t, &fakeRuntime{})
			if err := store.EnsureContainer(context.Background(), "agent-1", "agent-1", "codex"); err != nil {
				t.Fatalf("ensure container: %v", err)
			}
			if err := store.CreateSession(context.Background(), &storage.Session{
				ID: "session-1", ContainerID: "agent-1", Status: "running",
			}); err != nil {
				t.Fatalf("create session: %v", err)
			}
			manager.HandleEvent(runtime.Event{
				Method: tc.method,
				Params: json.RawMessage(`{"sessionId":"session-1"}`),
			})
			sess, err := store.GetSession(context.Background(), "session-1")
			if err != nil {
				t.Fatalf("get session: %v", err)
			}
			if sess.Status != tc.status || sess.ClosedAt == "" {
				t.Fatalf("terminal session=%+v", sess)
			}
		})
	}
}

// TestStartOnNamedContainer 会话入口不再拿 id 当 name 对拍：显式创建
// （name≠id）的容器 session start 放行（live #117 发现的 409）；非 codex
// framework 仍拒冲突。
func TestStartOnNamedContainer(t *testing.T) {
	ctx := context.Background()
	manager, store := newSessionTestManager(t, &fakeRuntime{})
	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-named", Name: "my-worker", Framework: "codex", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Start(ctx, StartParams{Agent: "ctr-named", Model: "m", Input: "hi"}); err != nil {
		t.Fatalf("name≠id 容器应可起会话: %v", err)
	}

	if err := store.CreateContainer(ctx, &storage.Container{ID: "ctr-pi", Name: "pi-worker", Framework: "pi", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Start(ctx, StartParams{Agent: "ctr-pi", Input: "hi"}); err == nil {
		t.Fatal("非 codex framework 应拒冲突")
	}
}

// TestClassifySessionError 错误码封闭枚举收敛表驱动（#187 期1）：枚举值原样
// 放行；枚举外/缺失 fail-closed 按 terminal 并保留原码（兼容旧版 TS 只发
// message 的跨版本共存窗口——worker 与 CP 可能短暂不同版）。
func TestClassifySessionError(t *testing.T) {
	for _, tc := range []struct {
		in, wantEffective, wantRaw string
	}{
		{in: "upstream_timeout", wantEffective: "upstream_timeout"},
		{in: "upstream_unavailable", wantEffective: "upstream_unavailable"},
		{in: "retriable", wantEffective: "retriable"},
		{in: "unknown", wantEffective: "unknown"},
		{in: "terminal", wantEffective: "terminal"},
		{in: "", wantEffective: "terminal"},                                              // 缺失（旧版 TS 无 code 字段）
		{in: "model_on_fire", wantEffective: "terminal", wantRaw: "model_on_fire"},       // 枚举外：保留原码
		{in: "UPSTREAM_TIMEOUT", wantEffective: "terminal", wantRaw: "UPSTREAM_TIMEOUT"}, // 大小写敏感
	} {
		effective, raw := classifySessionError(tc.in)
		if effective != tc.wantEffective || raw != tc.wantRaw {
			t.Fatalf("classifySessionError(%q) = (%q, %q), want (%q, %q)", tc.in, effective, raw, tc.wantEffective, tc.wantRaw)
		}
	}
}

// TestHandleEventSessionErrorCodeRecordsClassification 带 code 的 session.error：
// 分类进日志（code= 字段），行为与现状一致——仍 CloseSession failed（期 1
// 不改状态机的边界）。
func TestHandleEventSessionErrorCodeRecordsClassification(t *testing.T) {
	for _, tc := range []struct {
		name        string
		params      string
		wantCodeLog string
		wantRawLog  string // 空 = 不期待 code_raw 字段
	}{
		{
			name:        "网关码透传",
			params:      `{"sessionId":"session-1","error":{"code":"upstream_timeout","message":"上游响应超时"}}`,
			wantCodeLog: "code=upstream_timeout",
		},
		{
			name:        "对账收敛 unknown",
			params:      `{"sessionId":"session-1","error":{"code":"unknown","message":"turn 终结于 app-server 断连窗口"}}`,
			wantCodeLog: "code=unknown",
		},
		{
			name:        "枚举外 fail-closed 保留原码",
			params:      `{"sessionId":"session-1","error":{"code":"model_on_fire","message":"boom"}}`,
			wantCodeLog: "code=terminal",
			wantRawLog:  "code_raw=model_on_fire",
		},
		{
			name:        "缺 code（旧版 TS 跨版本窗口）",
			params:      `{"sessionId":"session-1","error":{"message":"legacy shape"}}`,
			wantCodeLog: "code=terminal",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "test.db"))
			if err != nil {
				t.Fatalf("open store: %v", err)
			}
			t.Cleanup(func() { _ = store.Close() })
			var buf bytes.Buffer
			manager := NewManager(&fakeRuntime{}, store, slog.New(slog.NewTextHandler(&buf, nil)))
			if err := store.EnsureContainer(context.Background(), "agent-1", "agent-1", "codex"); err != nil {
				t.Fatalf("ensure container: %v", err)
			}
			if err := store.CreateSession(context.Background(), &storage.Session{
				ID: "session-1", ContainerID: "agent-1", Status: "running",
			}); err != nil {
				t.Fatalf("create session: %v", err)
			}
			manager.HandleEvent(runtime.Event{Method: "session.error", Params: json.RawMessage(tc.params)})
			logged := buf.String()
			if !strings.Contains(logged, tc.wantCodeLog) {
				t.Fatalf("日志缺 %q：%s", tc.wantCodeLog, logged)
			}
			if tc.wantRawLog != "" && !strings.Contains(logged, tc.wantRawLog) {
				t.Fatalf("日志缺 %q：%s", tc.wantRawLog, logged)
			}
			if tc.wantRawLog == "" && strings.Contains(logged, "code_raw") {
				t.Fatalf("不应有 code_raw 字段：%s", logged)
			}
			// 行为不变：仍 CloseSession failed（期 1 边界）
			sess, err := store.GetSession(context.Background(), "session-1")
			if err != nil {
				t.Fatalf("get session: %v", err)
			}
			if sess.Status != "failed" || sess.ClosedAt == "" {
				t.Fatalf("session=%+v，应 failed+closed（行为不变）", sess)
			}
		})
	}
}
