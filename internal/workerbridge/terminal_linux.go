//go:build linux

package workerbridge

import (
	"context"
	"crypto/rand"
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
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	terminalUpgrade      = "paseo-terminal-v1"
	terminalLaunch       = "isolated-argv-v1"
	terminalLaunchHeader = "X-AP-Terminal-Launch"
	terminalRootHeader   = "X-AP-Terminal-Root"
	terminalRootMode     = "workspace-root-v1"
	terminalShell        = "/usr/local/bin/worker-terminal-shell"
	terminalLaunchBytes  = 32 * 1024
	terminalLaunchEnv    = 32
	terminalLaunchArgv   = 64
	terminalHome         = "/run/ap-worker-terminal"
	terminalAsset        = "/opt/paseo-terminal/terminal-worker.mjs"
	terminalPTYPolicy    = "/opt/paseo-terminal/ap-pty.mjs"
	terminalIdle         = 10 * time.Minute
)

var terminalSecretPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
var terminalEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type terminalProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
	home string
}

type terminalBroker struct {
	ctx               context.Context
	workerID, uid     string
	mu                sync.Mutex
	process           *terminalProcess
	controller        net.Conn
	idle              *time.Timer
	activityAvailable bool
	activityEpoch     string
	activityStreamKey string
	activityStream    *terminalActivityStream
}

// The terminal port runs only a TLS listener until an authenticated create connects.
func serveTerminalPort(ctx context.Context, listener net.Listener, conf *tls.Config, workerID, uid string) error {
	broker := &terminalBroker{ctx: ctx, workerID: workerID, uid: uid}
	if ingress, err := startTerminalActivityIngress(broker); err == nil {
		broker.activityAvailable = true
		defer ingress.Close()
	}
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
	if r.URL.RawQuery != "" || (r.URL.Path != "/v1/terminal" && r.URL.Path != codexActivityHooks && r.URL.Path != codexActivityEvents) {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("X-AP-Worker-ID") != b.workerID || r.Header.Get("X-AP-Pod-UID") != b.uid {
		http.Error(w, "Worker identity mismatch", http.StatusForbidden)
		return
	}
	switch r.URL.Path {
	case codexActivityHooks:
		b.serveCodexActivitySetting(w, r)
		return
	case codexActivityEvents:
		b.serveTerminalActivityStream(w, r)
		return
	}
	switch r.Method {
	case http.MethodHead:
		for _, asset := range [...]string{terminalAsset, terminalPTYPolicy} {
			if info, err := os.Stat(asset); err != nil || !info.Mode().IsRegular() {
				http.Error(w, "Terminal runtime unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		if terminalLaunchAvailable() {
			w.Header().Set(terminalLaunchHeader, terminalLaunch)
			w.Header().Set(terminalRootHeader, terminalRootMode)
		}
		if b.activityAvailable {
			w.Header().Set(codexActivityHeader, codexActivityMode)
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
	b.closeActivityStream()
	b.controller = remote
	streamKey := ""
	if b.activityAvailable {
		streamKey = rand.Text()
	}
	b.activityStreamKey = streamKey
	if b.idle != nil {
		b.idle.Stop()
		b.idle = nil
	}
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.controller == remote {
			b.closeActivityStream()
			b.activityStreamKey = ""
			b.controller = nil
			b.armIdle()
		}
	}()
	_ = remote.SetDeadline(time.Now().Add(3 * time.Second))
	launchHeader := ""
	if terminalLaunchAvailable() {
		launchHeader = terminalLaunchHeader + ": " + terminalLaunch + "\r\n"
		launchHeader += terminalRootHeader + ": " + terminalRootMode + "\r\n"
	}
	if b.activityAvailable {
		launchHeader += codexActivityHeader + ": " + codexActivityMode + "\r\n" +
			codexActivityStreamHeader + ": " + streamKey + "\r\n"
	}
	if _, err := fmt.Fprintf(reader, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\nX-AP-Terminal-Secret: %s\r\n%s\r\n", terminalUpgrade, secret, launchHeader); err != nil {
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
			p, err = b.startTerminalProcess()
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

func (b *terminalBroker) startTerminalProcess() (*terminalProcess, error) {
	if err := os.MkdirAll(terminalHome, 0700); err != nil {
		return nil, fmt.Errorf("create terminal runtime directory: %w", err)
	}
	home, err := os.MkdirTemp(terminalHome, "pty-")
	if err != nil {
		return nil, fmt.Errorf("create private terminal state: %w", err)
	}
	policy := terminalPTYPolicy
	if b.activityAvailable {
		policy = codexActivityPolicy
	}
	cmd := exec.Command("/usr/local/bin/node", "--import", policy, terminalAsset,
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

// The broker and installed shell are two entry points into the same image binary.
func terminalLaunchAvailable() bool {
	self, err := os.Stat("/proc/self/exe")
	if err != nil {
		return false
	}
	shell, err := os.Stat(terminalShell)
	return err == nil && os.SameFile(self, shell) && unix.Access(bridgeBwrap, unix.X_OK) == nil
}

// RunTerminalShell selects one of the fixed namespace layouts for a terminal.
func RunTerminalShell() error {
	if len(os.Args) < 2 {
		return fmt.Errorf("registered terminal directory is required")
	}
	options := os.Args[2:]
	var activityMounts []string
	if len(options) != 0 && options[0] == "--"+codexActivityBoundMode {
		if len(options) < 3 {
			return errors.New("missing Codex terminal activity launch arguments")
		}
		var err error
		activityMounts, err = codexActivityMounts(options[1])
		if err != nil {
			return err
		}
		options = options[1:]
		options[0] = "--" + terminalLaunch
	}
	envArgs, argv, err := terminalLaunchOptions(options)
	if err != nil {
		return err
	}
	rootView, envArgs, err := terminalRootProfile(envArgs)
	if err != nil {
		return err
	}
	if rootView && len(activityMounts) != 0 {
		return errors.New("root terminal profiles cannot use the managed Codex activity launch")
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
	if rootView {
		return execTerminalRoot(cwd, envArgs, argv)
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
	}
	// Apply hook environment only in the sandbox, not to node-pty, this
	// launcher, or the bwrap executable itself.
	return syscall.Exec(bridgeBwrap, slices.Concat(args, envArgs, activityMounts, []string{"--"}, argv), nil)
}

func terminalLaunchOptions(options []string) (envArgs, argv []string, err error) {
	argv = []string{"/bin/bash", "--noprofile", "--norc", "-i"}
	if len(options) == 0 {
		return nil, argv, nil
	}
	if options[0] != "--"+terminalLaunch || len(options) > 2+terminalLaunchEnv+terminalLaunchArgv {
		return nil, nil, fmt.Errorf("invalid isolated terminal launch")
	}
	size, separator := 0, -1
	for i, arg := range options[1:] {
		size += len(arg) + 1
		if size > terminalLaunchBytes || strings.ContainsRune(arg, 0) {
			return nil, nil, fmt.Errorf("invalid or oversized isolated terminal launch")
		}
		if separator < 0 && arg == "--" {
			separator = i + 1
		}
	}
	if separator < 1 || separator-1 > terminalLaunchEnv || len(options)-separator-1 > terminalLaunchArgv {
		return nil, nil, fmt.Errorf("invalid isolated terminal launch argument count")
	}
	if len(options) > separator+1 {
		argv = options[separator+1:]
		if argv[0] == "" || strings.HasPrefix(argv[0], "-") {
			return nil, nil, fmt.Errorf("invalid isolated terminal program")
		}
	}
	seen := make(map[string]struct{}, separator-1)
	envArgs = make([]string, 0, 3*(separator-1))
	for _, entry := range options[1:separator] {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || !terminalEnvName.MatchString(key) {
			return nil, nil, fmt.Errorf("invalid isolated terminal environment entry")
		}
		switch key {
		case "HOME", "PATH", "TERM", "LANG", "PASEO_TERMINAL_ID":
			return nil, nil, fmt.Errorf("isolated terminal environment overrides a reserved name")
		}
		if _, exists := seen[key]; exists {
			return nil, nil, fmt.Errorf("duplicate isolated terminal environment entry")
		}
		seen[key] = struct{}{}
		envArgs = append(envArgs, "--setenv", key, value)
	}
	return envArgs, argv, nil
}

func (b *terminalBroker) stopLocked() {
	b.closeActivityStream()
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
