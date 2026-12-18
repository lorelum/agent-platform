//go:build linux

// Package proctest provides shared Linux subreaper and bubblewrap helpers for
// workerbridge tests without polluting production pgreap APIs.
package proctest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const bridgeBwrapPath = "/usr/libexec/worker-bridge/bwrap"

// FindBwrap returns a working bwrap binary supporting user+pid namespaces.
// Call this BEFORE enabling PR_SET_CHILD_SUBREAPER in a helper process so the
// probe's own namespace init does not get adopted by the test subreaper.
// When WORKER_BRIDGE_TEST_PID_NAMESPACE=1 is set, missing/unusable bwrap fails
// the test instead of silently skipping.
func FindBwrap(t *testing.T, extraProbeArgs ...string) string {
	t.Helper()
	var candidates []string
	if _, err := os.Stat(bridgeBwrapPath); err == nil {
		candidates = append(candidates, bridgeBwrapPath)
	}
	if p, err := exec.LookPath("bwrap"); err == nil {
		candidates = append(candidates, p)
	}
	for _, candidate := range candidates {
		args := append([]string{"--unshare-user", "--unshare-pid"}, extraProbeArgs...)
		args = append(args, "--ro-bind", "/", "/", "--", "/bin/true")
		if err := exec.Command(candidate, args...).Run(); err == nil {
			return candidate
		}
	}
	if os.Getenv("WORKER_BRIDGE_TEST_PID_NAMESPACE") == "1" {
		t.Fatalf("WORKER_BRIDGE_TEST_PID_NAMESPACE=1 requires working bwrap; candidates=%v", candidates)
	}
	return ""
}

// AssertNoRemainingChildren scans /proc and fails if any child process (zombie
// or still alive) has PPid equal to the current process.
func AssertNoRemainingChildren(t *testing.T, phase string) {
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
		t.Fatalf("%s: remaining child processes (zombies or live descendants): %s", phase, strings.Join(leaked, "; "))
	}
}
