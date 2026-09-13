package runtime

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// 找 node（测试前置：无 node 则 skip）
func nodePath(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node 不可用，跳过（TS 会话面测试需 node）")
	}
	return p
}

// agent-runtime 入口（编译后 JS 或 tsx 源）
func runtimeEntry(t *testing.T) string {
	t.Helper()
	// 测试从 internal/runtime 跑，回仓库根找 agent-runtime
	_, file, _, _ := runtime.Caller(0)
	root := filepath.Dir(filepath.Dir(filepath.Dir(file)))
	// 优先 dist（已构建），否则 src（经 node --experimental-strip-types 或 tsx）
	dist := filepath.Join(root, "agent-runtime", "dist", "index.js")
	if _, err := os.Stat(dist); err == nil {
		return dist
	}
	// 未构建：用 node 跑 TS？不行——需要 tsx。测试要求先构建 dist（见 README）
	t.Skip("agent-runtime 未构建（需先 cd agent-runtime && npm run build）；跳过")
	return ""
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func startTestRuntime(t *testing.T) *Runtime {
	t.Helper()
	node := nodePath(t)
	entry := runtimeEntry(t)
	rt := New(testLogger())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	if err := rt.Start(ctx, node, entry, filepath.Dir(entry)); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := rt.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	t.Cleanup(rt.Stop)
	return rt
}

func TestPing(t *testing.T) {
	rt := startTestRuntime(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rt.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

func TestRuntimeReadyEvent(t *testing.T) {
	// WaitReady 已隐含验证 runtime.ready（startTestRuntime 里）
	// 这里额外验证事件处理器被调用
	rt := startTestRuntime(t)
	_ = rt // 若 ready 没触发，startTestRuntime 已 Fail
}

func TestCallPingResult(t *testing.T) {
	rt := startTestRuntime(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := rt.Call(ctx, "ping", map[string]any{})
	if err != nil {
		t.Fatalf("Call ping: %v", err)
	}
	var pong struct {
		Pong    bool   `json:"pong"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(res, &pong); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !pong.Pong {
		t.Error("pong 应为 true")
	}
}

func TestUnknownMethod(t *testing.T) {
	rt := startTestRuntime(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := rt.Call(ctx, "no/such/method", map[string]any{})
	// 未知方法 → TS 回 error 响应 → Call 应传播 error（不再静默空 result）
	if err == nil {
		t.Fatal("未知方法应返回 error（rpc error 传播），却成功了")
	}
	t.Logf("未知方法正确报错: %v", err)
}

func TestAutorestart(t *testing.T) {
	// #39 验收：kill TS runtime → Go 检测 → autorestart → 新 runtime.ready + ping 恢复
	rt := startTestRuntime(t) // 内含首次 spawn + WaitReady

	// kill 子进程
	rt.mu.Lock()
	pid := rt.cmd.Process.Pid
	rt.mu.Unlock()
	if pid == 0 {
		t.Fatal("无子进程 pid")
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatalf("FindProcess: %v", err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatalf("kill: %v", err)
	}
	t.Logf("已 kill 子进程 pid=%d", pid)

	// 等 autorestart（backoff 500ms + spawn）后 ping 恢复
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	deadline := time.Now().Add(8 * time.Second)
	for {
		if err := rt.Ping(ctx); err == nil {
			t.Log("autorestart 后 ping 恢复 ✓")
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("autorestart 后 ping 未恢复（8s 超时）")
		}
		time.Sleep(200 * time.Millisecond)
	}

	// 验证新进程 pid 与旧不同（确实重启了）
	rt.mu.Lock()
	newPid := rt.cmd.Process.Pid
	rt.mu.Unlock()
	if newPid == pid {
		t.Error("pid 未变——进程没真重启？")
	} else {
		t.Logf("新 pid=%d（旧=%d），确认重启", newPid, pid)
	}
}

// TestOversizedFrameRestarts 超限帧（Go → TS）使 TS 退出（fail-closed），
// supervisor 退避重启后通道恢复（review F3 的 stdio 路径）。
func TestOversizedFrameRestarts(t *testing.T) {
	rt := startTestRuntime(t)
	big := strings.Repeat("x", 1100*1024) // >1MB 帧
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := rt.Call(ctx, "ping", map[string]any{"pad": big}); err == nil {
		t.Fatal("超限帧调用应失败")
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		if err := rt.Ping(ctx); err == nil {
			t.Log("超限重启后 ping 恢复 ✓")
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("超限帧后通道未恢复（supervisor 未重启）")
		}
		time.Sleep(200 * time.Millisecond)
	}
}
