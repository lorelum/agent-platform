package pgreap

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Keep starts out of the interval between reaping a group leader and
// collecting its adopted descendants so a new child cannot reuse the old PGID.
var mu sync.Mutex

// Every bridge child has one wait owner. Group leaders reserve the entire
// PGID until Reap; plain commands reserve just their PID until Cmd.Wait.
var groups = make(map[int]bool)
var direct = make(map[int]*exec.Cmd)

// StartDirect starts a non-group command and returns its sole wait function.
func StartDirect(cmd *exec.Cmd) (func() error, error) {
	mu.Lock()
	defer mu.Unlock()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pid := cmd.Process.Pid
	direct[pid] = cmd
	return func() error {
		err := cmd.Wait()
		mu.Lock()
		if direct[pid] == cmd {
			delete(direct, pid)
		}
		mu.Unlock()
		return err
	}, nil
}

// WatchOrphans collects adopted PTY descendants, including jobs which changed
// sessions. SIGCHLD coalesces, so drain all eligible PIDs on each wake.
// A wildcard wait could consume a leader already observed with WNOWAIT.
func WatchOrphans() func() {
	exits := make(chan os.Signal, 1)
	signal.Notify(exits, syscall.SIGCHLD)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range exits {
			if err := reapOrphans(); err != nil {
				log.Printf("reap adopted children: %v", err)
			}
		}
	}()
	return func() {
		signal.Stop(exits)
		close(exits)
		<-done
	}
}

func reapOrphans() error {
	// /proc/<tid>/children is optional and can miss siblings during exits.
	// Stream the PID directory instead. Wait4 only accepts our own children.
	proc, err := os.Open("/proc")
	if err != nil {
		return err
	}
	defer proc.Close()
	for {
		names, err := proc.Readdirnames(128)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		for _, name := range names {
			if name[0] < '1' || name[0] > '9' {
				continue
			}
			pid, err := strconv.Atoi(name)
			if err != nil {
				continue
			}
			if err := reapUnowned(pid); err != nil {
				return fmt.Errorf("collect child %d: %w", pid, err)
			}
		}
	}
}

func reapUnowned(pid int) error {
	mu.Lock()
	defer mu.Unlock()
	if direct[pid] != nil || groups[pid] {
		return nil
	}
	pgid, err := unix.Getpgid(pid)
	if err == unix.ESRCH || groups[pgid] {
		return nil
	}
	if err != nil {
		return err
	}
	for {
		_, err := unix.Wait4(pid, nil, unix.WNOHANG, nil)
		if err == unix.ECHILD {
			return nil
		}
		if err != unix.EINTR {
			return err
		}
	}
}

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
	defer mu.Unlock()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	groups[cmd.Process.Pid] = true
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
		mu.Lock()
		defer mu.Unlock()

		defer delete(groups, h.pgid)
		h.cmdErr = h.cmd.Wait()
		deadline := time.NewTimer(limit)
		defer deadline.Stop()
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
