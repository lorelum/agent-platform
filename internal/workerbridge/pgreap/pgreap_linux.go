package pgreap

import (
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Keep starts out of the interval between reaping a group leader and
// collecting its adopted descendants so a new child cannot reuse the old PGID.
var mu sync.Mutex

// Handle owns the process-group lifecycle and subreaper cleanup for one
// exec.Cmd launched with Setpgid: true. It does not own business I/O.
type Handle struct {
	cmd      *exec.Cmd
	pgid     int
	exited   chan struct{}
	exitErr  error
	reapOnce sync.Once
	cmdErr   error
	reapErr  error
}

// Start launches cmd in its own process group under the shared PGID start lock
// and starts observing leader exit with WNOWAIT so the leader PID stays
// reserved until the caller sends its final group signal and calls Reap.
func Start(cmd *exec.Cmd) (*Handle, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	} else {
		attr := *cmd.SysProcAttr
		attr.Setpgid = true
		cmd.SysProcAttr = &attr
	}
	mu.Lock()
	err := cmd.Start()
	mu.Unlock()
	if err != nil {
		return nil, err
	}
	h := &Handle{
		cmd:    cmd,
		pgid:   cmd.Process.Pid,
		exited: make(chan struct{}),
	}
	go func() {
		var info unix.Siginfo
		for {
			err := unix.Waitid(unix.P_PID, h.pgid, &info, unix.WEXITED|unix.WNOWAIT, nil)
			if !errors.Is(err, unix.EINTR) {
				h.exitErr = err
				close(h.exited)
				return
			}
		}
	}()
	return h, nil
}

// Exited returns a channel closed once Waitid(WEXITED|WNOWAIT) observes that
// the group leader has terminated (still unreaped so PGID cannot be reused).
func (h *Handle) Exited() <-chan struct{} {
	return h.exited
}

// Kill delivers sig to the entire process group, ignoring ESRCH.
func (h *Handle) Kill(sig syscall.Signal) error {
	if err := unix.Kill(-h.pgid, sig); err != nil && !errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("signal process group %d: %w", h.pgid, err)
	}
	return nil
}

// WaitLeader waits outside the shared PGID lock for the group leader to exit,
// bounded by timeout when timeout > 0.
func (h *Handle) WaitLeader(timeout time.Duration) error {
	if timeout <= 0 {
		<-h.exited
	} else {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-h.exited:
		case <-timer.C:
			return fmt.Errorf("leader %d did not exit within %s", h.pgid, timeout)
		}
	}
	if h.exitErr != nil {
		return fmt.Errorf("observe leader exit: %w", h.exitErr)
	}
	return nil
}

// Reap reaps the group leader via cmd.Wait and then reaps all adopted
// descendants in -pgid under the shared PGID lock. At most one Reap executes
// per Handle so cmd.Wait always has a single owner.
//
// Callers must have already observed leader exit (via WaitLeader) and drained
// or closed any caller-owned pipes so cmd.Wait cannot block on I/O goroutines.
func (h *Handle) Reap(limit time.Duration) (cmdErr error, reapErr error) {
	h.reapOnce.Do(func() {
		deadline := time.NewTimer(limit)
		defer deadline.Stop()

		mu.Lock()
		defer mu.Unlock()

		h.cmdErr = h.cmd.Wait()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			pid, err := unix.Wait4(-h.pgid, nil, unix.WNOHANG, nil)
			switch {
			case errors.Is(err, unix.ECHILD):
				return
			case errors.Is(err, unix.EINTR), pid > 0:
				continue
			case err != nil:
				h.reapErr = fmt.Errorf("reap process group %d: %w", h.pgid, err)
				return
			}
			select {
			case <-tick.C:
			case <-deadline.C:
				h.reapErr = fmt.Errorf("process group %d descendants did not reap within %s", h.pgid, limit)
				return
			}
		}
	})
	return h.cmdErr, h.reapErr
}

// ReapAsync hands off final cmd.Wait and descendant reaping to a background
// goroutine once the leader eventually exits. Use this when WaitLeader times
// out so callers can return promptly without abandoning final reap ownership.
func (h *Handle) ReapAsync(limit time.Duration, onDone func(error)) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-h.exited
		killErr := h.Kill(syscall.SIGKILL)
		_, reapErr := h.Reap(limit)
		var observeErr error
		if h.exitErr != nil {
			observeErr = fmt.Errorf("observe leader exit: %w", h.exitErr)
		}
		if onDone != nil {
			onDone(errors.Join(observeErr, killErr, reapErr))
		}
	}()
	return done
}
