//go:build linux

package sandboxdaemon

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func startExecProcess(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
	return cmd.Start()
}

func signalProcessGroup(pgid int, term bool) error {
	if pgid <= 0 {
		return nil
	}
	sig := syscall.SIGKILL
	if term {
		sig = syscall.SIGTERM
	}
	err := syscall.Kill(-pgid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

// collectAdoptedChildren reads /proc/self/task/*/children to enumerate ONLY direct
// and reparented children owned by this process. External processes that entered the
// container PID namespace (PPID 0) are never listed and never signaled.
func collectAdoptedChildren() []int {
	matches, err := filepath.Glob("/proc/self/task/*/children")
	if err != nil || len(matches) == 0 {
		return nil
	}
	seen := make(map[int]struct{})
	var pids []int
	for _, p := range matches {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, field := range strings.Fields(string(raw)) {
			pid, err := strconv.Atoi(field)
			if err != nil || pid <= 1 {
				continue
			}
			if _, dup := seen[pid]; !dup {
				seen[pid] = struct{}{}
				pids = append(pids, pid)
			}
		}
	}
	return pids
}

// While the leader runs, only collect exited adoptees. cmd.Wait exclusively
// owns the leader; live workers, including detached ones, remain untouched.
func reapExitedChildren(leader int) {
	for _, pid := range collectAdoptedChildren() {
		if pid != leader {
			_, _ = syscall.Wait4(pid, nil, syscall.WNOHANG, nil)
		}
	}
}

// reapProcessTree cleans up remaining descendants strictly AFTER the leader has
// already been reaped by cmd.Wait (so Wait4 never races cmd.Wait).
//
//   - When running as container PID 1, it NEVER calls kill(-1). Instead it kills -pgid,
//     collects actually adopted children via /proc/self/task/*/children, kills each
//     adopted child (and its own detached pgid when child == pgid), reaps them, and
//     rescans until Wait4(-1, WNOHANG) reports ECHILD or deadline expires.
//   - When NOT PID 1 (host/WSL unit tests), ONLY -pgid is signaled and waited on;
//     it NEVER scans /proc and NEVER signals unrelated host processes.
func reapProcessTree(pgid int, deadline time.Time) bool {
	isPID1 := os.Getpid() == 1
	_ = signalProcessGroup(pgid, false)

	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()

	for {
		_ = signalProcessGroup(pgid, false)

		if isPID1 {
			for _, cpid := range collectAdoptedChildren() {
				if cpgid, err := syscall.Getpgid(cpid); err == nil && cpgid == cpid {
					_ = syscall.Kill(-cpid, syscall.SIGKILL)
				}
				_ = syscall.Kill(cpid, syscall.SIGKILL)
			}
			reapedAny := false
			for {
				var ws syscall.WaitStatus
				pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
				if errors.Is(err, syscall.ECHILD) {
					return true
				}
				if errors.Is(err, syscall.EINTR) {
					continue
				}
				if pid > 0 {
					reapedAny = true
					continue
				}
				if err != nil {
					return false
				}
				break
			}
			// Reaping an adopted parent can immediately reparent a grandchild to PID 1;
			// rescan right away without waiting for the next ticker interval.
			if reapedAny {
				continue
			}
		} else {
			for {
				var ws syscall.WaitStatus
				pid, err := syscall.Wait4(-pgid, &ws, syscall.WNOHANG, nil)
				if errors.Is(err, syscall.ECHILD) {
					return true
				}
				if errors.Is(err, syscall.EINTR) || pid > 0 {
					continue
				}
				if err != nil {
					return false
				}
				break
			}
		}

		if !time.Now().Before(deadline) {
			return false
		}
		<-tick.C
	}
}

func extractWaitOutcome(cmd *exec.Cmd, _ error) (exitCode *int, sigNum *int) {
	if cmd == nil || cmd.ProcessState == nil {
		return nil, nil
	}
	ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok {
		code := cmd.ProcessState.ExitCode()
		if code >= 0 {
			return &code, nil
		}
		return nil, nil
	}
	if ws.Signaled() {
		s := int(ws.Signal())
		return nil, &s
	}
	if ws.Exited() {
		c := ws.ExitStatus()
		return &c, nil
	}
	return nil, nil
}

func openLogFileNoBlock(root *os.Root, relPath string) (*os.File, error) {
	return root.OpenFile(relPath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
