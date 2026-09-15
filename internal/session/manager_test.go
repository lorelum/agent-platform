package session

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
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
	sessions, err := store.ListSessions(context.Background())
	if err != nil {
		t.Fatalf("list sessions: %v", err)
	}
	if len(sessions) != 1 || sessions[0].ID != sessionID {
		t.Fatalf("sessions=%+v", sessions)
	}
	if sessions[0].Model != "gpt-test" {
		t.Fatalf("model=%q, want %q", sessions[0].Model, "gpt-test")
	}
}

func TestStartFailureClosesSession(t *testing.T) {
	startErr := errors.New("runtime unavailable")
	manager, store := newSessionTestManager(t, &fakeRuntime{
		callFn: func(context.Context, string, any) (json.RawMessage, error) {
			return nil, startErr
		},
	})
	if _, err := manager.Start(context.Background(), StartParams{Agent: "agent-1", Input: "hello"}); !errors.Is(err, startErr) {
		t.Fatalf("start err=%v, want wrapped runtime error", err)
	}
	sessions, err := store.ListSessions(context.Background())
	if err != nil {
		t.Fatalf("list sessions: %v", err)
	}
	if len(sessions) != 1 || sessions[0].Status != "failed" || sessions[0].ClosedAt == "" {
		t.Fatalf("failed session=%+v", sessions)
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
			sessions, err := store.ListSessions(context.Background())
			if err != nil {
				t.Fatalf("list sessions: %v", err)
			}
			if len(sessions) != 1 || sessions[0].Status != tc.status || sessions[0].ClosedAt == "" {
				t.Fatalf("terminal session=%+v", sessions)
			}
		})
	}
}

// TestStartOnNamedContainer 会话入口不再拿 id 当 name 对拍：显式创建
//（name≠id）的容器 session start 放行（live #117 发现的 409）；非 codex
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
