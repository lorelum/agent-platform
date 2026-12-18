//go:build linux

package runhost

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"golang.org/x/sys/unix"
)

func TestRunHostAndNativePoolReapSubreaper(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestRunHostReapSubreaperHelper$", "-test.v")
	cmd.Env = append(os.Environ(), "RUNHOST_SUBREAPER_HELPER=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("runhost subreaper helper failed: %v\n%s", err, out)
	}
}

func TestRunHostReapSubreaperHelper(t *testing.T) {
	if os.Getenv("RUNHOST_SUBREAPER_HELPER") != "1" {
		return
	}
	bwrap := findRunhostBwrap(t)
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		t.Fatalf("PR_SET_CHILD_SUBREAPER: %v", err)
	}
	wrapCmd := func(ctx context.Context, script string) *exec.Cmd {
		if bwrap != "" {
			return exec.CommandContext(ctx, bwrap,
				"--unshare-user", "--unshare-pid", "--die-with-parent",
				"--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc",
				"--", "/bin/sh", "-c", script,
			)
		}
		return exec.CommandContext(ctx, "/bin/sh", "-c", script)
	}

	// 1. Agent Run normal completion + cancelled run with orphaned grandchild.
	const convID = "00000000-0000-0000-0000-000000000101"
	const runID1 = "00000000-0000-0000-0000-000000000102"
	h := &Host{
		ctx:    t.Context(),
		uid:    "pod-reap-test",
		root:   t.TempDir(),
		active: make(map[string]*activeRun),
		command: func(ctx context.Context, _, _ string) *exec.Cmd {
			return wrapCmd(ctx, `read -r boot; sleep 30 >/dev/null 2>&1 & echo '{"type":"ready"}'; read -r inp; echo '{"type":"succeeded","result":"done"}'`)
		},
	}
	m := wire.Manifest{
		ConversationID: convID,
		RunID:          runID1,
		Revision:       1,
		ContentID:      "bound",
		Input:          "hello",
		Tools:          []string{},
	}
	if _, status := h.start(m); status != http.StatusAccepted {
		t.Fatalf("start status = %d, want 202", status)
	}
	h.Wait()
	assertRunhostNoRemainingChildren(t, "after agent run normal exit")

	// Cancelled run while runner is blocked after ready.
	const cancelConvID = "00000000-0000-0000-0000-000000000201"
	const cancelRunID = "00000000-0000-0000-0000-000000000202"
	cancelHost := &Host{
		ctx:    t.Context(),
		uid:    "pod-reap-cancel",
		root:   t.TempDir(),
		active: make(map[string]*activeRun),
		command: func(ctx context.Context, _, _ string) *exec.Cmd {
			return wrapCmd(ctx, `read -r boot; sleep 30 >/dev/null 2>&1 & echo '{"type":"ready"}'; read -r inp; sleep 30`)
		},
	}
	cm := wire.Manifest{
		ConversationID: cancelConvID,
		RunID:          cancelRunID,
		Revision:       1,
		ContentID:      "bound",
		Input:          "wait",
		Tools:          []string{},
	}
	if _, status := cancelHost.start(cm); status != http.StatusAccepted {
		t.Fatalf("cancel run start status = %d, want 202", status)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		cancelHost.mu.Lock()
		r := cancelHost.active[cm.RunID]
		ready := r != nil && r.Status == wire.Running
		cancelHost.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancelHost.mu.Lock()
	if r := cancelHost.active[cm.RunID]; r != nil && r.cancel != nil {
		r.cancel()
	}
	cancelHost.mu.Unlock()
	cancelHost.Wait()
	assertRunhostNoRemainingChildren(t, "after cancelled agent run")

	// 2. Native tool pool reuse + close with orphaned grandchild.
	pool := newNativeToolPool(t.Context(), t.TempDir(), false, func(ctx context.Context, _ string, _, _ bool) *exec.Cmd {
		return wrapCmd(ctx, `sleep 30 >/dev/null 2>&1 & while IFS= read -r line; do id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p'); printf '{"id":"%s","result":{"ok":true}}\n' "$id"; done`)
	})
	for i := range 2 {
		res, ok := pool.call(t.Context(), "read", fmt.Sprintf("call-%d", i), json.RawMessage(`{"path":"a"}`))
		if !ok || !strings.Contains(res, `"ok":true`) {
			t.Fatalf("pool call %d got=(%q, %v)", i, res, ok)
		}
	}
	pool.Close()
	assertRunhostNoRemainingChildren(t, "after native tool pool close")
}

func findRunhostBwrap(t *testing.T) string {
	t.Helper()
	var candidates []string
	if _, err := os.Stat("/usr/libexec/worker-bridge/bwrap"); err == nil {
		candidates = append(candidates, "/usr/libexec/worker-bridge/bwrap")
	}
	if p, err := exec.LookPath("bwrap"); err == nil {
		candidates = append(candidates, p)
	}
	for _, candidate := range candidates {
		probe := exec.Command(candidate, "--unshare-user", "--unshare-pid", "--ro-bind", "/", "/", "--", "/bin/true")
		if err := probe.Run(); err == nil {
			return candidate
		}
	}
	if os.Getenv("WORKER_BRIDGE_TEST_PID_NAMESPACE") == "1" {
		t.Fatalf("WORKER_BRIDGE_TEST_PID_NAMESPACE=1 requires working bwrap; candidates=%v", candidates)
	}
	return ""
}

func assertRunhostNoRemainingChildren(t *testing.T, phase string) {
	t.Helper()
	self := strconv.Itoa(os.Getpid())
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatalf("read /proc: %v", err)
	}
	var leaked []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "status"))
		if err != nil {
			continue
		}
		var ppid, state, name string
		for _, line := range strings.Split(string(data), "\n") {
			switch {
			case strings.HasPrefix(line, "Name:"):
				name = strings.TrimSpace(strings.TrimPrefix(line, "Name:"))
			case strings.HasPrefix(line, "State:"):
				state = strings.TrimSpace(strings.TrimPrefix(line, "State:"))
			case strings.HasPrefix(line, "PPid:"):
				ppid = strings.TrimSpace(strings.TrimPrefix(line, "PPid:"))
			}
		}
		if ppid == self {
			leaked = append(leaked, fmt.Sprintf("pid=%s name=%s state=%s", entry.Name(), name, state))
		}
	}
	if len(leaked) > 0 {
		t.Fatalf("%s: remaining child processes: %s", phase, strings.Join(leaked, "; "))
	}
}
