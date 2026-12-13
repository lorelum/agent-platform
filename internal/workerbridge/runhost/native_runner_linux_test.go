//go:build linux

package runhost

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
)

func TestNativeToolRejectsUnselectedOrInvalidCalls(t *testing.T) {
	h := &Host{nativeCommand: func(context.Context, string, string) *exec.Cmd {
		t.Fatal("rejected native call launched the executor")
		return nil
	}}
	m := wire.Manifest{NativeTools: []string{"read"}}
	for _, test := range []struct{ name, args, want string }{
		{"bash", `{"command":"true"}`, "tool_not_selected"},
		{"read", `[]`, wire.RunCommandInvalid},
	} {
		t.Run(test.name, func(t *testing.T) {
			reply := h.executeNativeTool(t.Context(), t.TempDir(), m, runnerFrame{
				CallID: "fixture-call", ToolName: test.name, Arguments: []byte(test.args),
			})
			if reply.Error != test.want {
				t.Fatalf("failure = %q, want %q", reply.Error, test.want)
			}
		})
	}
}

// TestHelperNativeWorker is invoked as a subprocess by nativeToolPool tests.
func TestHelperNativeWorker(t *testing.T) {
	if os.Getenv("AP_TEST_NATIVE_WORKER") != "1" {
		return
	}
	pid := os.Getpid()
	mode := os.Getenv("AP_TEST_WORKER_MODE")
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var req struct {
			ID         string          `json:"id"`
			Name       string          `json:"name"`
			ToolCallID string          `json:"toolCallId"`
			Params     json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			continue
		}
		var params struct {
			Action string `json:"action"`
		}
		_ = json.Unmarshal(req.Params, &params)
		switch params.Action {
		case "sleep":
			time.Sleep(5 * time.Second)
		case "crash":
			os.Exit(1)
		case "bad_json":
			fmt.Println("not-json")
			continue
		case "wrong_id":
			fmt.Printf(`{"id":"wrong","result":{"content":[{"type":"text","text":"bad"}]}}` + "\n")
			continue
		case "oversize":
			fmt.Printf(`{"id":%q,"result":{"content":[{"type":"text","text":%q}]}}`+"\n", req.ID, strings.Repeat("x", maxNativeResult+64))
			continue
		}
		resp := map[string]any{
			"id": req.ID,
			"result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("%s:%d:%s", mode, pid, req.Name)}},
				"details": map[string]any{"pid": pid, "mode": mode},
			},
		}
		data, _ := json.Marshal(resp)
		fmt.Println(string(data))
	}
	os.Exit(0)
}

func helperWorkerSpawn(t *testing.T, spawns *[]struct{ readOnly, withNode bool }, mu *sync.Mutex) func(context.Context, string, bool, bool) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return func(ctx context.Context, _ string, readOnly, withNode bool) *exec.Cmd {
		mu.Lock()
		*spawns = append(*spawns, struct{ readOnly, withNode bool }{readOnly, withNode})
		mu.Unlock()
		mode := "rw"
		if readOnly {
			mode = "ro"
		}
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestHelperNativeWorker$")
		cmd.Env = append(os.Environ(), "AP_TEST_NATIVE_WORKER=1", "AP_TEST_WORKER_MODE="+mode)
		return cmd
	}
}

func parseWorkerPID(t *testing.T, raw string) (string, int) {
	t.Helper()
	var body struct {
		Result struct {
			Details struct {
				PID  int    `json:"pid"`
				Mode string `json:"mode"`
			} `json:"details"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(raw), &body); err != nil || body.Result.Details.PID == 0 {
		t.Fatalf("unexpected worker response %q: %v", raw, err)
	}
	return body.Result.Details.Mode, body.Result.Details.PID
}

func TestNativeToolPoolReusesROAndSeparatesRW(t *testing.T) {
	var mu sync.Mutex
	var spawns []struct{ readOnly, withNode bool }
	pool := newNativeToolPool(t.Context(), t.TempDir(), true, helperWorkerSpawn(t, &spawns, &mu))
	defer pool.Close()

	h := &Host{}
	m := wire.Manifest{NativeTools: []string{"glob", "grep", "lsp", "read", "bash"}}

	call := func(tool string) (string, int) {
		t.Helper()
		reply := h.executeNativeToolWithPool(t.Context(), t.TempDir(), m, runnerFrame{
			CallID: "c-" + tool, ToolName: tool, Arguments: []byte(`{"action":"ok"}`),
		}, pool)
		if reply.Error != "" {
			t.Fatalf("tool %s failed: %s", tool, reply.Error)
		}
		return parseWorkerPID(t, reply.Result)
	}

	m1, pidRO1 := call("glob")
	m2, pidRO2 := call("grep")
	m3, pidRO3 := call("lsp")
	if m1 != "ro" || m2 != "ro" || m3 != "ro" || pidRO1 != pidRO2 || pidRO2 != pidRO3 {
		t.Fatalf("RO tools did not reuse one RO worker: (%s,%d) (%s,%d) (%s,%d)", m1, pidRO1, m2, pidRO2, m3, pidRO3)
	}

	mw1, pidRW1 := call("read")
	mw2, pidRW2 := call("bash")
	if mw1 != "rw" || mw2 != "rw" || pidRW1 != pidRW2 {
		t.Fatalf("RW tools did not reuse one RW worker: (%s,%d) (%s,%d)", mw1, pidRW1, mw2, pidRW2)
	}
	if pidRO1 == pidRW1 {
		t.Fatalf("RO and RW shared worker PID %d", pidRO1)
	}

	mu.Lock()
	gotSpawns := append([]struct{ readOnly, withNode bool }(nil), spawns...)
	mu.Unlock()
	if len(gotSpawns) != 2 || !gotSpawns[0].readOnly || !gotSpawns[0].withNode || gotSpawns[1].readOnly || gotSpawns[1].withNode {
		t.Fatalf("unexpected worker spawns: %+v", gotSpawns)
	}

	pool.Close()
	for _, pid := range []int{pidRO1, pidRW1} {
		if err := syscall.Kill(pid, 0); !os.IsNotExist(err) && err != syscall.ESRCH {
			t.Fatalf("worker PID %d still alive after pool.Close(): %v", pid, err)
		}
	}
}

func TestNativeToolPoolRecoversFromFailures(t *testing.T) {
	var mu sync.Mutex
	var spawns []struct{ readOnly, withNode bool }
	pool := newNativeToolPool(t.Context(), t.TempDir(), false, helperWorkerSpawn(t, &spawns, &mu))
	pool.callTimeout = 120 * time.Millisecond
	defer pool.Close()

	h := &Host{}
	m := wire.Manifest{NativeTools: []string{"grep"}}

	okCall := func() int {
		t.Helper()
		reply := h.executeNativeToolWithPool(t.Context(), t.TempDir(), m, runnerFrame{
			CallID: "ok", ToolName: "grep", Arguments: []byte(`{"action":"ok"}`),
		}, pool)
		if reply.Error != "" {
			t.Fatalf("expected healthy call, got error %q", reply.Error)
		}
		_, pid := parseWorkerPID(t, reply.Result)
		return pid
	}

	prevPID := okCall()
	for _, action := range []string{"sleep", "crash", "bad_json", "wrong_id", "oversize"} {
		reply := h.executeNativeToolWithPool(t.Context(), t.TempDir(), m, runnerFrame{
			CallID: action, ToolName: "grep", Arguments: []byte(`{"action":"` + action + `"}`),
		}, pool)
		if reply.Error == "" {
			t.Fatalf("action %q unexpectedly succeeded: %s", action, reply.Result)
		}
		newPID := okCall()
		if newPID == prevPID {
			t.Fatalf("action %q did not replace broken worker PID %d", action, prevPID)
		}
		prevPID = newPID
	}
}

func TestNativeToolWorkerCapabilityGateFallbackToOneShot(t *testing.T) {
	// Legacy OMP assets without native-tool-worker-v1 must keep using one-shot EOF protocol.
	legacyDir := t.TempDir()
	hLegacy, err := residentAt(t.Context(), "pod-legacy", t.TempDir(), legacyDir, nil, func(ctx context.Context, _ string, _ string) *exec.Cmd {
		// Simulates pre-#521 native-tools.ts that blocks on readFileSync(0) until stdin EOF.
		return exec.CommandContext(ctx, "/bin/sh", "-c", `cat >/dev/null; printf '{"result":{"content":[{"type":"text","text":"oneshot-ok"}]}}'`)
	})
	if err != nil {
		t.Fatal(err)
	}
	if hLegacy.nativeToolWorker {
		t.Fatal("legacy assetDir without marker unexpectedly enabled nativeToolWorker")
	}
	hLegacy.SetNativeWorkerCommand(func(context.Context, string, bool, bool) *exec.Cmd {
		t.Fatal("legacy assets must not spawn pooled native worker")
		return nil
	})
	reply := hLegacy.executeNativeToolWithPool(t.Context(), t.TempDir(), wire.Manifest{NativeTools: []string{"read"}}, runnerFrame{
		CallID: "legacy-1", ToolName: "read", Arguments: []byte(`{"path":"a.txt"}`),
	}, nil)
	if reply.Error != "" || !strings.Contains(reply.Result, "oneshot-ok") {
		t.Fatalf("legacy one-shot fallback failed: %+v", reply)
	}

	// Assets carrying the exact marker opt into the pooled worker protocol.
	modernDir := t.TempDir()
	if err := os.WriteFile(modernDir+"/native-tool-worker-v1", []byte("native_tool_worker/v1\n"), 0444); err != nil {
		t.Fatal(err)
	}
	hModern, err := residentAt(t.Context(), "pod-modern", t.TempDir(), modernDir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !hModern.nativeToolWorker {
		t.Fatal("modern assetDir with native-tool-worker-v1 did not enable nativeToolWorker")
	}
}
