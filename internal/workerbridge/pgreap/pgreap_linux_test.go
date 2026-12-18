//go:build linux

package pgreap

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/workerbridge/internal/proctest"
	"golang.org/x/sys/unix"
)

func TestReapSubreaperDescendants(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestPGReapSubreaperHelper$", "-test.v")
	cmd.Env = append(os.Environ(), "PGREAP_SUBREAPER_HELPER=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("subreaper helper failed: %v\n%s", err, out)
	}
}

func TestPGReapSubreaperHelper(t *testing.T) {
	if os.Getenv("PGREAP_SUBREAPER_HELPER") != "1" {
		return
	}
	bwrap := proctest.FindBwrap(t)
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		t.Fatalf("PR_SET_CHILD_SUBREAPER: %v", err)
	}

	// 1. Orphaned grandchild in the same process group.
	for i := range 3 {
		cmd := exec.Command("/bin/sh", "-c", "sleep 30 >/dev/null 2>&1 & echo ok")
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		h, err := Start(cmd)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(stdout)
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(data)) != "ok" {
			t.Fatalf("iter %d: unexpected output %q", i, string(data))
		}
		if err := h.WaitLeader(2 * time.Second); err != nil {
			t.Fatalf("iter %d: WaitLeader: %v", i, err)
		}
		if err := h.Kill(syscall.SIGKILL); err != nil {
			t.Fatalf("iter %d: Kill: %v", i, err)
		}
		cmdErr, reapErr := h.Reap(2 * time.Second)
		if cmdErr != nil || reapErr != nil {
			t.Fatalf("iter %d: Reap cmdErr=%v reapErr=%v", i, cmdErr, reapErr)
		}
	}
	proctest.AssertNoRemainingChildren(t, "after orphaned grandchild rounds")

	// 2. Deterministic WaitLeader timeout -> ReapAsync handoff:
	// caller times out, adjacent process group runs unblocked, then delayed leader
	// exits and ReapAsync finishes cmd.Wait + descendant reap with zero zombies.
	{
		cmd := exec.Command("/bin/sh", "-c", "sleep 30 >/dev/null 2>&1 & echo ready; read -r _")
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		h, err := Start(cmd)
		if err != nil {
			t.Fatal(err)
		}
		marker := make([]byte, len("ready\n"))
		if _, err := io.ReadFull(stdout, marker); err != nil {
			t.Fatalf("read ready marker: %v", err)
		}
		// Short WaitLeader deterministically times out while leader is blocked on stdin.
		if err := h.WaitLeader(40 * time.Millisecond); err == nil {
			t.Fatal("expected WaitLeader timeout while leader is still running")
		}
		var asyncErr error
		done := h.ReapAsync(2*time.Second, func(err error) { asyncErr = err })

		// Adjacent normal process group must start and reap without blocking.
		adjStart := time.Now()
		adj := exec.Command("/bin/sh", "-c", "echo adjacent")
		adjOut, err := adj.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		adjH, err := Start(adj)
		if err != nil {
			t.Fatal(err)
		}
		if b, err := io.ReadAll(adjOut); err != nil || strings.TrimSpace(string(b)) != "adjacent" {
			t.Fatalf("adjacent output = (%q, %v)", string(b), err)
		}
		if err := adjH.WaitLeader(2 * time.Second); err != nil {
			t.Fatalf("adjacent WaitLeader: %v", err)
		}
		_ = adjH.Kill(syscall.SIGKILL)
		if cmdErr, reapErr := adjH.Reap(2 * time.Second); cmdErr != nil || reapErr != nil {
			t.Fatalf("adjacent Reap cmdErr=%v reapErr=%v", cmdErr, reapErr)
		}
		if time.Since(adjStart) > time.Second {
			t.Fatalf("adjacent group stalled during pending ReapAsync: %s", time.Since(adjStart))
		}

		// Now release the delayed leader so it exits; ReapAsync must reap leader + grandchild.
		_ = stdin.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("ReapAsync did not finish after delayed leader exit")
		}
		if asyncErr != nil {
			t.Fatalf("ReapAsync returned error: %v", asyncErr)
		}
		proctest.AssertNoRemainingChildren(t, "after WaitLeader timeout + ReapAsync recovery")
	}

	// 3. Real bwrap --unshare-user --unshare-pid rounds (mandatory when WORKER_BRIDGE_TEST_PID_NAMESPACE=1).
	if bwrap != "" {
		const rounds = 6
		var wg sync.WaitGroup
		errs := make(chan error, rounds)
		for i := range rounds {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				cmd := exec.Command(bwrap,
					"--unshare-user", "--unshare-pid", "--die-with-parent",
					"--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc",
					"--", "/bin/sh", "-c", "sleep 30 >/dev/null 2>&1 & echo bwrap-ok",
				)
				stdout, err := cmd.StdoutPipe()
				if err != nil {
					errs <- fmt.Errorf("round %d pipe: %w", idx, err)
					return
				}
				h, err := Start(cmd)
				if err != nil {
					errs <- fmt.Errorf("round %d start: %w", idx, err)
					return
				}
				data, err := io.ReadAll(stdout)
				if err != nil {
					errs <- fmt.Errorf("round %d read: %w", idx, err)
					return
				}
				if strings.TrimSpace(string(data)) != "bwrap-ok" {
					errs <- fmt.Errorf("round %d unexpected output %q", idx, string(data))
					return
				}
				if err := h.WaitLeader(2 * time.Second); err != nil {
					errs <- fmt.Errorf("round %d wait leader: %w", idx, err)
					return
				}
				if err := h.Kill(syscall.SIGKILL); err != nil {
					errs <- fmt.Errorf("round %d kill: %w", idx, err)
					return
				}
				cmdErr, reapErr := h.Reap(2 * time.Second)
				if cmdErr != nil || reapErr != nil {
					errs <- fmt.Errorf("round %d reap cmdErr=%v reapErr=%v", idx, cmdErr, reapErr)
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
		proctest.AssertNoRemainingChildren(t, "after real bwrap rounds")
	}
}

func TestConcurrentStartDoesNotBlockOnLongCommand(t *testing.T) {
	longCmd := exec.Command("/bin/sh", "-c", "echo started; sleep 3")
	longOut, err := longCmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	longH, err := Start(longCmd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = longH.Kill(syscall.SIGKILL)
		_ = longH.WaitLeader(2 * time.Second)
		_, _ = longH.Reap(2 * time.Second)
	}()

	buf := make([]byte, len("started\n"))
	if _, err := io.ReadFull(longOut, buf); err != nil {
		t.Fatalf("read long command ready marker: %v", err)
	}

	start := time.Now()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c := exec.Command("/bin/sh", "-c", "echo fast")
			out, err := c.StdoutPipe()
			if err != nil {
				errs <- err
				return
			}
			h, err := Start(c)
			if err != nil {
				errs <- err
				return
			}
			b, err := io.ReadAll(out)
			if err != nil {
				errs <- err
				return
			}
			if strings.TrimSpace(string(b)) != "fast" {
				errs <- fmt.Errorf("short %d: got %q", idx, string(b))
				return
			}
			if err := h.WaitLeader(2 * time.Second); err != nil {
				errs <- err
				return
			}
			_ = h.Kill(syscall.SIGKILL)
			if cmdErr, reapErr := h.Reap(2 * time.Second); cmdErr != nil || reapErr != nil {
				errs <- fmt.Errorf("short %d: cmdErr=%v reapErr=%v", idx, cmdErr, reapErr)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("short commands blocked behind long command: took %s", elapsed)
	}
}
