//go:build linux

package workerbridge

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

const terminalRootHome = ".ap-terminal-home"

// Consume the selector outside the sandbox. Legacy profiles keep their existing mounts.
func terminalRootProfile(envArgs []string) (bool, []string, error) {
	for i := 0; i < len(envArgs); i += 3 {
		if envArgs[i+1] == "AP_TERMINAL_ROOT" {
			if envArgs[i+2] != "1" {
				return false, nil, errors.New("AP_TERMINAL_ROOT must be 1")
			}
			return true, slices.Delete(envArgs, i, i+3), nil
		}
	}
	return false, envArgs, nil
}

func execTerminalRoot(cwd string, envArgs, argv []string) error {
	// Anchor both writable mounts before invoking bwrap. The user owns the
	// contents of the PVC, including the home name, so that name can be a symlink.
	const dirFlags = unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW
	root, err := unix.Open(workspace, dirFlags, 0)
	if err != nil {
		return fmt.Errorf("open root terminal workspace: %w", err)
	}
	defer unix.Close(root)
	if err := unix.Mkdirat(root, terminalRootHome, 0700); err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("create root terminal home: %w", err)
	}
	home, err := unix.Openat(root, terminalRootHome, dirFlags, 0)
	if err != nil {
		return fmt.Errorf("open root terminal home: %w", err)
	}
	defer unix.Close(home)

	args := []string{
		bridgeBwrap, "--unshare-all", "--unshare-user", "--disable-userns", "--die-with-parent",
		"--uid", "0", "--gid", "0", "--cap-drop", "ALL",
		"--ro-bind", "/usr", "/usr", "--symlink", "usr/bin", "/bin",
		"--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64",
		"--ro-bind", "/etc/passwd", "/etc/passwd", "--ro-bind", "/etc/group", "/etc/group",
		"--ro-bind-try", "/opt/agents/codex", "/opt/agents/codex",
		"--ro-bind-try", "/opt/agents/omp", "/opt/agents/omp",
		"--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp",
		"--bind-fd", strconv.Itoa(root), workspace, "--bind-fd", strconv.Itoa(home), "/root",
		"--chdir", cwd,
		"--clearenv", "--setenv", "HOME", "/root",
		"--setenv", "PATH", "/root/.local/bin:/opt/agents/codex/node_modules/.bin:/opt/agents/omp/bin:/usr/local/bin:/usr/bin:/bin",
		"--setenv", "NPM_CONFIG_PREFIX", "/root/.local",
		"--setenv", "LANG", "C.UTF-8", "--setenv", "TERM", "xterm-256color",
		"--setenv", "PASEO_TERMINAL_ID", os.Getenv("PASEO_TERMINAL_ID"),
	}
	return syscall.Exec(bridgeBwrap, slices.Concat(args, envArgs, []string{"--"}, argv), nil)
}
