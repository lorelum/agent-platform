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
	"strings"
	"testing"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/workerbridge/internal/proctest"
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
	bwrap := proctest.FindBwrap(t)
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		t.Fatalf("PR_SET_CHILD_SUBREAPER: %v", err)
	}

	wrapCmd := func(ctx context.Context, script string, bindDir string) *exec.Cmd {
		if bwrap != "" {
			args := []string{
				"--unshare-user", "--unshare-pid", "--die-with-parent",
				"--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc",
			}
			if bindDir != "" {
				args = append(args, "--bind", bindDir, bindDir)
			}
			args = append(args, "--", "/bin/sh", "-c", script)
			return exec.CommandContext(ctx, bwrap, args...)
		}
		return exec.CommandContext(ctx, "/bin/sh", "-c", script)
	}

	// 1. Agent Run normal completion: assert real succeeded terminal record AND zero remaining children.
	const convID = "00000000-0000-0000-0000-000000000101"
	const runID1 = "00000000-0000-0000-0000-000000000102"
	h := &Host{
		ctx:    t.Context(),
		uid:    "pod-reap-test",
		root:   t.TempDir(),
		active: make(map[string]*activeRun),
		command: func(ctx context.Context, _, _ string) *exec.Cmd {
			return wrapCmd(ctx, `read -r boot; sleep 30 >/dev/null 2>&1 & echo '{"type":"ready"}'; read -r inp; echo '{"type":"succeeded","result":"done"}'`, "")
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
	rec, err := readRecord(filepath.Join(h.root, m.RunID))
	if err != nil {
		t.Fatalf("read normal run record: %v", err)
	}
	if rec.Status != wire.Succeeded || rec.Result != "done" || rec.Failure != "" {
		t.Fatalf("normal run terminal record = %+v, want status=succeeded result=done failure=\"\"", rec)
	}
	proctest.AssertNoRemainingChildren(t, "after agent run normal exit")

	// 2. Agent Run cancelled mid-execution: must observe Running + prompt delivery before cancel,
	// assert non-nil active cancel target, verify terminal record, and assert zero remaining children.
	const cancelConvID = "00000000-0000-0000-0000-000000000201"
	const cancelRunID = "00000000-0000-0000-0000-000000000202"
	markerDir := t.TempDir()
	promptMarker := filepath.Join(markerDir, "prompt-received")
	cancelHost := &Host{
		ctx:    t.Context(),
		uid:    "pod-reap-cancel",
		root:   t.TempDir(),
		active: make(map[string]*activeRun),
		command: func(ctx context.Context, _, _ string) *exec.Cmd {
			script := fmt.Sprintf(`read -r boot; sleep 30 >/dev/null 2>&1 & echo '{"type":"ready"}'; read -r inp; printf 'ok' > %q; sleep 30`, promptMarker)
			return wrapCmd(ctx, script, markerDir)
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
	observedRunning := false
	for time.Now().Before(deadline) {
		cancelHost.mu.Lock()
		r := cancelHost.active[cm.RunID]
		ready := r != nil && r.Status == wire.Running
		cancelHost.mu.Unlock()
		if ready {
			if _, statErr := os.Stat(promptMarker); statErr == nil {
				observedRunning = true
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !observedRunning {
		t.Fatalf("cancelled run %s did not reach Running + prompt delivery within 3s", cm.RunID)
	}
	cancelHost.mu.Lock()
	activeCancel := cancelHost.active[cm.RunID]
	cancelHost.mu.Unlock()
	if activeCancel == nil || activeCancel.cancel == nil {
		t.Fatalf("active run %s missing cancel func before cancellation", cm.RunID)
	}
	activeCancel.cancel()
	cancelHost.Wait()
	cancelRec, err := readRecord(filepath.Join(cancelHost.root, cm.RunID))
	if err != nil {
		t.Fatalf("read cancelled run record: %v", err)
	}
	if cancelRec.Status != wire.Unknown || cancelRec.Failure != "runner_result_missing_after_prompt" {
		t.Fatalf("cancelled run record = %+v, want status=unknown failure=runner_result_missing_after_prompt", cancelRec)
	}
	proctest.AssertNoRemainingChildren(t, "after cancelled agent run")

	// 3. Native tool pool reuse + normal close with orphaned grandchild.
	pool := newNativeToolPool(t.Context(), t.TempDir(), false, func(ctx context.Context, _ string, _, _ bool) *exec.Cmd {
		return wrapCmd(ctx, `sleep 30 >/dev/null 2>&1 & while IFS= read -r line; do id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p'); printf '{"id":"%s","result":{"ok":true}}\n' "$id"; done`, "")
	})
	for i := range 2 {
		res, ok := pool.call(t.Context(), "read", fmt.Sprintf("call-%d", i), json.RawMessage(`{"path":"a"}`))
		if !ok || !strings.Contains(res, `"ok":true`) {
			t.Fatalf("pool call %d got=(%q, %v)", i, res, ok)
		}
	}
	pool.Close()
	proctest.AssertNoRemainingChildren(t, "after native tool pool normal close")

	// 4. Native tool pool mid-call cancellation with orphaned grandchild.
	toolMarkerDir := t.TempDir()
	toolEntered := filepath.Join(toolMarkerDir, "tool-entered")
	cancelPool := newNativeToolPool(t.Context(), t.TempDir(), false, func(ctx context.Context, _ string, _, _ bool) *exec.Cmd {
		script := fmt.Sprintf(`sleep 30 >/dev/null 2>&1 & read -r line; printf 'entered' > %q; sleep 30`, toolEntered)
		return wrapCmd(ctx, script, toolMarkerDir)
	})
	callCtx, cancelCall := context.WithCancel(t.Context())
	callDone := make(chan bool, 1)
	go func() {
		_, ok := cancelPool.call(callCtx, "read", "call-cancel", json.RawMessage(`{"path":"a"}`))
		callDone <- ok
	}()
	entered := false
	enterDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(enterDeadline) {
		if _, err := os.Stat(toolEntered); err == nil {
			entered = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !entered {
		cancelCall()
		cancelPool.Close()
		t.Fatal("native tool worker did not enter blocked call within 3s")
	}
	cancelCall()
	select {
	case ok := <-callDone:
		if ok {
			t.Fatal("cancelled native tool call unexpectedly succeeded")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled native tool call did not return within 3s")
	}
	cancelPool.Close()
	proctest.AssertNoRemainingChildren(t, "after native tool pool mid-call cancel")
}
