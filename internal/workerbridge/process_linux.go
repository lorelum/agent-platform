package workerbridge

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/lorelum/agent-platform/internal/workerbridge/pgreap"
	"golang.org/x/sys/unix"
)

const (
	stdinGrace = 500 * time.Millisecond
	reapLimit  = 2 * time.Second
)

type process struct {
	cmd                   *exec.Cmd
	group                 *pgreap.Handle
	stdin, stdout, stderr *os.File
	exited                <-chan struct{}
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
	cmd.Stdin, cmd.Stdout, cmd.Stderr = child[0], child[1], child[2]
	group, err := pgreap.Start(cmd)
	if err != nil {
		for _, f := range parent {
			f.Close()
		}
		return nil, fmt.Errorf("spawn process monitor: %w", err)
	}
	return &process{
		cmd:    cmd,
		group:  group,
		stdin:  parent[0],
		stdout: parent[1],
		stderr: parent[2],
		exited: group.Exited(),
	}, nil
}

// The group addresses bubblewrap and its namespace init. Killing PID 1
// makes Linux kill and reap every process in its PID namespace, even setsid
// children. Wait for the init via the monitor or as the adopting subreaper.
func (p *process) reap() (syscall.WaitStatus, error) {
	p.stdin.Close()
	// Closing stdin gives native code a chance to exit while the monitor
	// can still report its status. A group TERM would also kill the monitor.
	timer := time.NewTimer(stdinGrace)
	select {
	case <-p.exited:
	case <-timer.C:
	}
	timer.Stop()
	if err := p.group.Kill(unix.SIGKILL); err != nil {
		return 0, fmt.Errorf("stop bubblewrap and namespace init: %w", err)
	}
	// Waitid must finish before Cmd.Wait reaps the leader.
	if err := p.group.WaitLeader(reapLimit); err != nil {
		p.group.ReapAsync(reapLimit, nil)
		return 0, fmt.Errorf("leader did not exit after SIGKILL: %w", err)
	}
	err, reapErr := p.group.Reap(reapLimit)
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return 0, fmt.Errorf("reap bubblewrap monitor: %w", err)
	}
	if reapErr != nil {
		return 0, fmt.Errorf("reap namespace init: %w", reapErr)
	}
	return p.cmd.ProcessState.Sys().(syscall.WaitStatus), nil
}
