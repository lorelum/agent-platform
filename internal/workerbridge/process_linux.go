package workerbridge

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	stdinGrace = 500 * time.Millisecond
	reapLimit  = 2 * time.Second
)

// Keep starts out of the interval between reaping a group leader and
// collecting its adopted init. A new bridge child could reuse the old PGID.
var processGroups sync.Mutex

type process struct {
	cmd                   *exec.Cmd
	stdin, stdout, stderr *os.File
	exited                chan struct{}
	exitErr               error
}

func startProcess(cmd *exec.Cmd) (*process, error) {
	var parent, child [3]*os.File
	for i := range parent {
		r, w, err := os.Pipe()
		if err != nil {
			for j := range i {
				parent[j].Close()
				child[j].Close()
			}
			return nil, fmt.Errorf("create stdio pipe: %w", err)
		}
		parent[i], child[i] = r, w
		if i == 0 {
			parent[i], child[i] = w, r
		}
	}
	defer func() {
		for _, f := range child {
			f.Close()
		}
	}()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = child[0], child[1], child[2]
	processGroups.Lock()
	err := cmd.Start()
	processGroups.Unlock()
	if err != nil {
		for _, f := range parent {
			f.Close()
		}
		return nil, fmt.Errorf("spawn process monitor: %w", err)
	}
	p := &process{cmd: cmd, stdin: parent[0], stdout: parent[1], stderr: parent[2], exited: make(chan struct{})}
	go func() {
		// Reserve the leader PID until the last group signal has been sent.
		var info unix.Siginfo
		for {
			err := unix.Waitid(unix.P_PID, cmd.Process.Pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
			if !errors.Is(err, unix.EINTR) {
				p.exitErr = err
				close(p.exited)
				return
			}
		}
	}()
	return p, nil
}

// The group addresses bubblewrap and its namespace init. Killing PID 1
// makes Linux kill and reap every process in its PID namespace, even setsid
// children. Wait for the init via the monitor or as the adopting subreaper.
func (p *process) reap() (syscall.WaitStatus, error) {
	pgid := p.cmd.Process.Pid
	p.stdin.Close()
	// Closing stdin gives native code a chance to exit while the monitor
	// can still report its status. A group TERM would also kill the monitor.
	timer := time.NewTimer(stdinGrace)
	select {
	case <-p.exited:
	case <-timer.C:
	}
	timer.Stop()
	if err := unix.Kill(-pgid, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
		return 0, fmt.Errorf("stop bubblewrap and namespace init: %w", err)
	}
	deadline := time.NewTimer(reapLimit)
	defer deadline.Stop()
	// Waitid must finish before Cmd.Wait reaps the leader.
	select {
	case <-p.exited:
		if p.exitErr != nil {
			return 0, fmt.Errorf("observe leader exit: %w", p.exitErr)
		}
	case <-deadline.C:
		return 0, fmt.Errorf("leader did not exit after SIGKILL")
	}
	processGroups.Lock()
	defer processGroups.Unlock()
	err := p.cmd.Wait()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return 0, fmt.Errorf("reap bubblewrap monitor: %w", err)
	}
	status := p.cmd.ProcessState.Sys().(syscall.WaitStatus)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		pid, err := unix.Wait4(-pgid, nil, unix.WNOHANG, nil)
		switch {
		case errors.Is(err, unix.ECHILD):
			return status, nil
		case errors.Is(err, unix.EINTR), pid > 0:
			continue
		case err != nil:
			return 0, fmt.Errorf("reap namespace init: %w", err)
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			return 0, fmt.Errorf("namespace init did not reap after SIGKILL")
		}
	}
}
