package lifecycle

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/storage"
)

// recordingRegistrar 记录每次 Register 的 id+refs（fakeRegistrar 只计数，
// 恢复测试需要断言 refs 恢复正确性）。
type recordingRegistrar struct {
	mu      sync.Mutex
	calls   []string
	refs    []k8s.ObjectRefs
	failFor map[string]error
}

func (r *recordingRegistrar) Register(_ context.Context, id string, refs k8s.ObjectRefs) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, id)
	r.refs = append(r.refs, refs)
	return r.failFor[id]
}

func (r *recordingRegistrar) Unregister(context.Context, string) error { return nil }

func (r *recordingRegistrar) registered() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

func (r *recordingRegistrar) lastRefs() k8s.ObjectRefs {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.refs) == 0 {
		return k8s.ObjectRefs{}
	}
	return r.refs[len(r.refs)-1]
}

func TestRestoreRunningRegistersRunningContainers(t *testing.T) {
	store := openLifecycleStore(t)
	seedContainer(t, store, "codex-worker-1", "running", `{"deployment":"codex-worker-1","service":"codex-worker-1","config_map":"codex-worker-1-config","complete":true,"source":"adopted"}`)
	seedContainer(t, store, "codex-worker-2", "failed", "")
	seedContainer(t, store, "codex-worker-3", "creating", "")

	reg := &recordingRegistrar{}
	RestoreRunning(context.Background(), store, reg, "agents", testLogger())

	got := reg.registered()
	if len(got) != 1 || got[0] != "codex-worker-1" {
		t.Fatalf("期望只注册 running 容器 codex-worker-1， got %v", got)
	}
	refs := reg.lastRefs()
	if refs.Service != "codex-worker-1" || refs.Namespace != "agents" || refs.ConfigMap != "codex-worker-1-config" {
		t.Fatalf("refs 未从 DB 恢复: %+v", refs)
	}
}

func TestRestoreRunningFallsBackToIDDerivedRefs(t *testing.T) {
	store := openLifecycleStore(t)
	seedContainer(t, store, "codex-worker-9", "running", "")

	reg := &recordingRegistrar{}
	RestoreRunning(context.Background(), store, reg, "agents", testLogger())

	refs := reg.lastRefs()
	if refs.Service != "codex-worker-9" || refs.Deployment != "codex-worker-9" {
		t.Fatalf("refs 未按 ID 推导: %+v", refs)
	}
	if refs.Secret == "" {
		t.Fatalf("推导 refs 缺 IPC secret: %+v", refs)
	}
}

func TestRestoreRunningContinuesPastFailures(t *testing.T) {
	store := openLifecycleStore(t)
	seedContainer(t, store, "codex-worker-1", "running", "")
	seedContainer(t, store, "codex-worker-2", "running", "")

	reg := &recordingRegistrar{failFor: map[string]error{
		"codex-worker-1": errors.New("dial 暂不可达"),
	}}
	RestoreRunning(context.Background(), store, reg, "agents", testLogger())

	if got := reg.registered(); len(got) != 2 {
		t.Fatalf("单容器失败不应中断恢复，期望 2 次注册，got %v", got)
	}
}

// seedContainer 写入最小合法容器行（refs 可空）。
func seedContainer(t *testing.T, store *storage.Store, id, status, refsJSON string) {
	t.Helper()
	c := &storage.Container{ID: id, Name: id, Framework: "codex", Status: status, K8sRefsJSON: refsJSON}
	if status == "failed" {
		c.FailureReason = storage.FailureReasonProvisionFailed
	}
	if err := store.CreateContainer(context.Background(), c); err != nil {
		t.Fatal(err)
	}
}

func testLogger() *slog.Logger { return nil } // RestoreRunning 对 nil 落 slog.Default
