package workerbridge

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	termGrace = 500 * time.Millisecond
	reapLimit = 2 * time.Second
)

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
	if err := cmd.Start(); err != nil {
		for _, f := range parent {
			f.Close()
		}
		return nil, fmt.Errorf("spawn native process: %w", err)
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

// reap stops the process group before releasing the leader PID, then reaps
// adopted children in that group. A missed deadline requires container exit.
func (p *process) reap() (syscall.WaitStatus, error) {
	pgid := p.cmd.Process.Pid
	p.stdin.Close()
	if err := unix.Kill(-pgid, unix.SIGTERM); err != nil && !errors.Is(err, unix.ESRCH) {
		return 0, fmt.Errorf("terminate process group: %w", err)
	}
	time.Sleep(termGrace)
	if err := unix.Kill(-pgid, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
		return 0, fmt.Errorf("kill process group: %w", err)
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
	err := p.cmd.Wait()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return 0, fmt.Errorf("reap leader: %w", err)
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
			return 0, fmt.Errorf("reap process group: %w", err)
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			return 0, fmt.Errorf("process group did not reap after SIGKILL")
		}
	}
}
