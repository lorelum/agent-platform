//go:build linux

package workerbridge

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	terminalUpgrade = "paseo-terminal-v1"
	terminalHome    = "/run/ap-worker-terminal"
	terminalAsset   = "/opt/paseo-terminal/terminal-worker.mjs"
	terminalIdle    = 10 * time.Minute
)

var terminalSecretPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

type terminalProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
	home string
}

type terminalBroker struct {
	ctx           context.Context
	workerID, uid string
	mu            sync.Mutex
	process       *terminalProcess
	controller    net.Conn
	idle          *time.Timer
}

// The terminal port runs only a TLS listener until an authenticated create connects.
func serveTerminalPort(ctx context.Context, listener net.Listener, conf *tls.Config, workerID, uid string) error {
	broker := &terminalBroker{ctx: ctx, workerID: workerID, uid: uid}
	server := &http.Server{
		TLSConfig: conf.Clone(), Handler: broker,
		ReadHeaderTimeout: 3 * time.Second, WriteTimeout: 10 * time.Second,
		IdleTimeout: 3 * time.Second, MaxHeaderBytes: 8 * 1024,
	}
	defer broker.stop()
	defer context.AfterFunc(ctx, func() { _ = server.Close() })()
	if err := server.ServeTLS(listener, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve Worker terminal TLS: %w", err)
	}
	return nil
}

func (b *terminalBroker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/terminal" || r.URL.RawQuery != "" {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("X-AP-Worker-ID") != b.workerID || r.Header.Get("X-AP-Pod-UID") != b.uid {
		http.Error(w, "Worker identity mismatch", http.StatusForbidden)
		return
	}
	switch r.Method {
	case http.MethodHead:
		if _, err := os.Stat(terminalAsset); err != nil {
			http.Error(w, "Terminal runtime unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case http.MethodDelete:
		b.stop()
		w.WriteHeader(http.StatusNoContent)
	case http.MethodGet:
		if !strings.EqualFold(r.Header.Get("Connection"), "Upgrade") || r.Header.Get("Upgrade") != terminalUpgrade || r.ContentLength != 0 {
			http.Error(w, "Terminal upgrade required", http.StatusBadRequest)
			return
		}
		b.upgrade(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (b *terminalBroker) upgrade(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	if b.ctx.Err() != nil {
		b.mu.Unlock()
		http.Error(w, "Worker stopping", http.StatusServiceUnavailable)
		return
	}
	if b.process == nil && r.Header.Get("X-AP-Terminal-Start") != "1" {
		b.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	startup, cancel := context.WithTimeout(r.Context(), 7*time.Second)
	defer cancel()
	local, secret, err := b.connect(startup, r.Header.Get("X-AP-Terminal-Start") == "1")
	if err != nil {
		b.mu.Unlock()
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
		} else {
			http.Error(w, "Terminal runtime unavailable", http.StatusServiceUnavailable)
		}
		return
	}
	defer local.Close()
	remote, reader, err := http.NewResponseController(w).Hijack()
	if err != nil {
		b.armIdle()
		b.mu.Unlock()
		return
	}
	defer remote.Close()
	if b.controller != nil {
		_ = b.controller.Close()
	}
	b.controller = remote
	if b.idle != nil {
		b.idle.Stop()
		b.idle = nil
	}
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.controller == remote {
			b.controller = nil
			b.armIdle()
		}
	}()
	_ = remote.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := fmt.Fprintf(reader, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\nX-AP-Terminal-Secret: %s\r\n\r\n", terminalUpgrade, secret); err != nil {
		return
	}
	if err := reader.Flush(); err != nil {
		return
	}
	_ = remote.SetDeadline(time.Time{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer local.Close()
		_, _ = io.Copy(local, reader)
	}()
	_, _ = io.Copy(remote, local)
	_ = remote.Close()
	<-done
}

// connect and the timer transitions run under mu. The terminal worker owns its PTYs and replay.
func (b *terminalBroker) connect(ctx context.Context, start bool) (net.Conn, string, error) {
	for {
		p := b.process
		if p != nil {
			select {
			case <-p.done:
				b.process = nil
				continue
			default:
			}
		} else {
			if !start {
				return nil, "", os.ErrNotExist
			}
			var err error
			p, err = startTerminalProcess()
			if err != nil {
				return nil, "", err
			}
			b.process = p
			b.armIdle()
		}
		var record struct {
			SocketPath string `json:"socketPath"`
			Secret     string `json:"secret"`
		}
		data, err := os.ReadFile(filepath.Join(p.home, "terminal-worker", fmt.Sprintf("%d.json", p.cmd.Process.Pid)))
		if err == nil && json.Unmarshal(data, &record) == nil && terminalSecretPattern.MatchString(record.Secret) {
			local, err := (&net.Dialer{}).DialContext(ctx, "unix", record.SocketPath)
			if err == nil {
				return local, record.Secret, nil
			}
		}
		select {
		case <-ctx.Done():
			return nil, "", fmt.Errorf("wait for terminal runtime: %w", ctx.Err())
		case <-p.done:
			b.process = nil
			return nil, "", os.ErrNotExist
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func startTerminalProcess() (*terminalProcess, error) {
	if err := os.MkdirAll(terminalHome, 0700); err != nil {
		return nil, fmt.Errorf("create terminal runtime directory: %w", err)
	}
	home, err := os.MkdirTemp(terminalHome, "pty-")
	if err != nil {
		return nil, fmt.Errorf("create private terminal state: %w", err)
	}
	cmd := exec.Command("/usr/local/bin/node", terminalAsset,
		"--paseo-terminal-worker", "ap", "--paseo-home", home, "--paseo-version", "0.18.2")
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + home, "LANG=C.UTF-8"}
	cmd.Dir, cmd.Stderr = "/", os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(home)
		return nil, fmt.Errorf("start terminal runtime: %w", err)
	}
	p := &terminalProcess{cmd: cmd, done: make(chan struct{}), home: home}
	go func() {
		_ = cmd.Wait()
		_ = os.RemoveAll(home)
		close(p.done)
	}()
	return p, nil
}

func (b *terminalBroker) armIdle() {
	if b.idle != nil {
		b.idle.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(terminalIdle, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.idle == timer && b.controller == nil {
			b.stopLocked()
		}
	})
	b.idle = timer
}

func (b *terminalBroker) stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopLocked()
}

// RunTerminalShell mounts only the registered terminal's workspace directory.
func RunTerminalShell() error {
	if len(os.Args) != 2 {
		return fmt.Errorf("registered terminal directory is required")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve terminal directory: %w", err)
	}
	if cwd != os.Args[1] {
		return fmt.Errorf("terminal directory does not match its registered directory")
	}
	dir, err := workspaceDir(workspace, cwd)
	if err != nil {
		return err
	}
	defer dir.Close()
	fd := int(dir.Fd())
	source := fmt.Sprintf("/proc/self/fd/%d", fd)
	resolved, err := os.Readlink(source)
	if err != nil || resolved != cwd {
		return fmt.Errorf("terminal directory changed or resolves outside the registered directory")
	}
	if _, err := unix.FcntlInt(dir.Fd(), unix.F_SETFD, 0); err != nil {
		return fmt.Errorf("retain terminal directory for sandbox mount: %w", err)
	}
	args := []string{
		bridgeBwrap, "--unshare-all", "--unshare-user", "--disable-userns", "--die-with-parent",
		"--ro-bind", "/usr", "/usr", "--symlink", "usr/bin", "/bin",
		"--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64",
		"--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp", "--dir", "/home/terminal",
		"--bind-fd", fmt.Sprint(fd), cwd, "--chdir", cwd,
		"--clearenv", "--setenv", "HOME", "/home/terminal", "--setenv", "PATH", "/usr/bin:/bin",
		"--setenv", "LANG", "C.UTF-8", "--setenv", "TERM", "xterm-256color",
		"--setenv", "PASEO_TERMINAL_ID", os.Getenv("PASEO_TERMINAL_ID"),
		"--", "/bin/bash", "--noprofile", "--norc", "-i",
	}
	return syscall.Exec(bridgeBwrap, args, nil)
}

func (b *terminalBroker) stopLocked() {
	if b.idle != nil {
		b.idle.Stop()
		b.idle = nil
	}
	if b.controller != nil {
		_ = b.controller.Close()
		b.controller = nil
	}
	if p := b.process; p != nil {
		b.process = nil
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
			_ = p.cmd.Process.Kill()
			<-p.done
		}
	}
}
