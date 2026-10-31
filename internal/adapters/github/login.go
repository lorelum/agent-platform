package github

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/lorelum/agent-platform/internal/assembly/connections"
)

const LoginRoot = "/dev/shm/agent-platform-github"
const GHPath = "/usr/local/bin/gh"

// Login uses private directories on the container's existing tmpfs, not /tmp/PVC.
type Login struct{ path, root string }

func NewLogin(ctx context.Context) (*Login, error) {
	if err := requireMemoryFS("/dev/shm"); err != nil {
		return nil, err
	}
	if err := os.Mkdir(LoginRoot, 0700); err != nil && !os.IsExist(err) {
		return nil, fmt.Errorf("create GitHub login memory directory: %w", err)
	}
	if err := requireMemoryFS(LoginRoot); err != nil {
		return nil, err
	}
	info, err := os.Lstat(LoginRoot)
	if err != nil || info.Mode().Perm() != 0700 {
		return nil, errors.New("GitHub login memory directory must be private")
	}
	entries, err := os.ReadDir(LoginRoot)
	if err != nil {
		return nil, fmt.Errorf("read GitHub login memory directory: %w", err)
	}
	// A container restart can retain its Pod's emptyDir. No attempt is resumed.
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(LoginRoot, entry.Name())); err != nil {
			return nil, fmt.Errorf("clear interrupted GitHub login: %w", err)
		}
	}
	l := &Login{path: GHPath, root: LoginRoot}
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := l.command(checkCtx, LoginRoot, "--version")
	var output limitedOutput
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil || !strings.HasPrefix(output.String(), "gh version "+connections.Version+" ") {
		return nil, errors.New("CP requires native gh " + connections.Version)
	}
	return l, nil
}

func (l *Login) command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, l.path, args...)
	// No inherited token, host login, proxy/debug, keyring session, browser or shell.
	cmd.Env = []string{
		"HOME=" + dir, "GH_CONFIG_DIR=" + dir, "XDG_CONFIG_HOME=" + dir,
		"XDG_CACHE_HOME=" + dir, "XDG_DATA_HOME=" + dir, "TMPDIR=" + dir,
		"PATH=/nonexistent", "GH_HOST=github.com", "GH_PROMPT_DISABLED=1",
		"GH_NO_UPDATE_NOTIFIER=1", "GH_NO_EXTENSION_UPDATE_NOTIFIER=1",
		"NO_COLOR=1", "TERM=dumb", "LANG=C.UTF-8",
	}
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	// nil stdin is /dev/null: gh cannot prompt, open a browser or configure Git.
	return cmd
}

func (l *Login) Login(ctx context.Context, publish func(connections.DeviceCode)) (token string, err error) {
	dir, err := os.MkdirTemp(l.root, "attempt-")
	if err != nil {
		return "", errors.New("GitHub login memory space unavailable")
	}
	defer func() {
		if cleanup := os.RemoveAll(dir); cleanup != nil {
			token, err = "", connections.ErrLoginCleanup
		}
	}()
	cmd := l.command(ctx, dir, "auth", "login", "--hostname", "github.com", "--web", "--git-protocol", "https", "--skip-ssh-key", "--insecure-storage")
	// Native gh's default scopes are repo, read:org, gist. No --scopes, SSH
	// upload, credential-store fallback or interactive Git setup is permitted.
	cmd.Stderr = &loginOutput{publish: publish}
	if err := cmd.Run(); err != nil {
		return "", errors.New("GitHub native login failed")
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	cmd = l.command(ctx, dir, "auth", "token", "--hostname", "github.com")
	var output limitedOutput
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil || output.overflow {
		return "", errors.New("GitHub native token unavailable")
	}
	token = strings.TrimSpace(output.String())
	if token == "" || strings.ContainsAny(token, "\r\n\x00") {
		return "", errors.New("GitHub native token invalid")
	}
	return token, nil
}

// The fixed native version emits these two lines without color when not a TTY.
// Retain neither raw output nor unexpected error text, even on parse failures.
var userCodeLine = regexp.MustCompile(`^! First copy your one-time code: ([A-Z0-9]{4}-[A-Z0-9]{4})$`)

const verificationLine = "Open this URL to continue in your web browser: https://github.com/login/device"

type loginOutput struct {
	line     []byte
	dropping bool
	code     connections.DeviceCode
	publish  func(connections.DeviceCode)
}

func (w *loginOutput) Write(p []byte) (int, error) {
	for _, b := range p {
		if b == '\n' {
			if !w.dropping {
				line := strings.TrimSpace(string(w.line))
				if match := userCodeLine.FindStringSubmatch(line); match != nil {
					w.code.UserCode = match[1]
				}
				if line == verificationLine {
					w.code.VerificationURI = "https://github.com/login/device"
				}
				if w.code.UserCode != "" && w.code.VerificationURI != "" {
					w.publish(w.code)
				}
			}
			w.line, w.dropping = w.line[:0], false
		} else if !w.dropping {
			if len(w.line) == 512 {
				w.line, w.dropping = w.line[:0], true
			} else {
				w.line = append(w.line, b)
			}
		}
	}
	return len(p), nil
}

type limitedOutput struct {
	buffer   bytes.Buffer
	overflow bool
}

func (w *limitedOutput) String() string { return w.buffer.String() }

func (w *limitedOutput) Write(p []byte) (int, error) {
	if w.buffer.Len()+len(p) > 8192 {
		w.overflow = true
		return len(p), nil
	}
	return w.buffer.Write(p)
}
