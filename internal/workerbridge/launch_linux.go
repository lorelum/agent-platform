package workerbridge

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lorelum/agent-platform/internal/workerbridge/runhost"
	"golang.org/x/sys/unix"
)

const (
	bridgeBwrap        = "/usr/libexec/worker-bridge/bwrap"
	codexBinary        = "/opt/agents/codex/node_modules/.bin/codex"
	ompProgramDir      = "/opt/agents/omp"
	ompLegacyRunnerDir = ompProgramDir + "/runner"
	ompBinary          = ompProgramDir + "/bin/omp"
	ompExtension       = "/opt/paseo-worker-assets/paseo-background-work.mjs"
	workspace          = "/workspace"
)

func workspaceDir(rootPath, cwd string) (*os.File, error) {
	rel, err := filepath.Rel(rootPath, cwd)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("workspace directory outside allowed root")
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, fmt.Errorf("open workspace root: %w", err)
	}
	defer root.Close()
	dir, err := root.OpenFile(rel, unix.O_PATH|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, fmt.Errorf("open workspace directory: %w", err)
	}
	return dir, nil
}

func fixedCommand(req startRequest, dir *os.File) (*exec.Cmd, error) {
	var cmd *exec.Cmd
	switch req.Launch {
	case "codex-app-server":
		if req.OMP != nil {
			return nil, fmt.Errorf("OMP options on a Codex launch")
		}
		cmd = exec.Command(codexBinary, "app-server")
		if req.Codex != nil && req.Codex.Goals {
			cmd.Args = append(cmd.Args, "--enable", "goals")
		}
	case "omp-rpc-ui":
		if req.Codex != nil {
			return nil, fmt.Errorf("Codex options on an OMP launch")
		}
		options := req.OMP
		if options == nil {
			options = &ompStart{}
		}
		args, err := ompArgs(*options)
		if err != nil {
			return nil, err
		}
		if info, err := os.Stat(ompExtension); err != nil || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("matching OMP background-work extension is missing at %s", ompExtension)
		}
		cmd = exec.Command(ompBinary, args...)
	default:
		return nil, fmt.Errorf("unsupported launch item")
	}
	// Linux chdir happens before exec closes the CLOEXEC directory descriptor.
	cmd.Dir = "/proc/self/fd/" + strconv.FormatUint(uint64(dir.Fd()), 10)
	cmd.Env = childEnv()
	return cmd, nil
}

func isolatedCommand(req startRequest, dir *os.File) (*exec.Cmd, error) {
	cmd, err := fixedCommand(req, dir)
	if err != nil {
		return nil, err
	}
	return namespaceCommand(bridgeBwrap, cmd), nil
}

func namespaceCommand(bwrap string, native *exec.Cmd) *exec.Cmd {
	args := append(namespaceArgs(),
		"--dev-bind", "/", "/",
		"--tmpfs", "/etc/worker-bridge", "--tmpfs", "/etc/ipc", "--tmpfs", "/root/.paseo",
		"--tmpfs", terminalHome, "--proc", "/proc", "--",
	)
	cmd := exec.Command(bwrap, append(args, native.Args...)...)
	cmd.Dir, cmd.Env = native.Dir, native.Env
	return cmd
}

func namespaceArgs() []string {
	return []string{"--unshare-user", "--unshare-pid", "--die-with-parent"}
}

// The sandbox sees its own writable directories, not the container root or
// credential mounts. Only report-capable Runs get a dedicated result mount.
func isolatedRunCommandAt(hostRunnerDir string) func(context.Context, string, string) *exec.Cmd {
	return func(ctx context.Context, dir, result string) *exec.Cmd {
		return isolatedRunCommandFor(ctx, bridgeBwrap, ompProgramDir, hostRunnerDir, dir, result)
	}
}

func isolatedRunCommandFor(ctx context.Context, bwrap, ompDir, hostRunnerDir, dir, result string) *exec.Cmd {
	args := append(namespaceArgs(),
		"--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp",
		"--ro-bind", "/usr", "/usr",
		"--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64",
		"--symlink", "usr/bin", "/bin",
		"--ro-bind", "/etc/ssl/certs", "/etc/ssl/certs",
		"--ro-bind", "/etc/resolv.conf", "/etc/resolv.conf",
		"--ro-bind", "/etc/hosts", "/etc/hosts",
		"--ro-bind", "/etc/nsswitch.conf", "/etc/nsswitch.conf",
	)
	if hostRunnerDir == filepath.Join(ompDir, "runner") {
		args = append(args, "--ro-bind", ompDir, ompProgramDir)
	} else {
		args = append(args,
			"--dir", ompProgramDir,
			"--ro-bind", filepath.Join(ompDir, "bin"), ompProgramDir+"/bin",
			"--ro-bind", filepath.Join(ompDir, "node_modules"), ompProgramDir+"/node_modules",
			"--ro-bind", filepath.Join(ompDir, "package.json"), ompProgramDir+"/package.json",
			"--ro-bind", hostRunnerDir, ompLegacyRunnerDir,
		)
	}
	if info, err := os.Stat(filepath.Join(hostRunnerDir, "skills")); err == nil && info.IsDir() {
		args = append(args, "--tmpfs", ompLegacyRunnerDir+"/skills")
	}
	args = append(args,
		"--ro-bind", "/etc/omp-config", "/etc/omp-config",
		"--bind", filepath.Join(dir, "work"), "/run/agent/work",
		"--bind", filepath.Join(dir, "home"), "/run/agent/home",
		"--bind", filepath.Join(dir, "history"), "/run/agent/history",
	)
	if result != "" {
		args = append(args, "--bind", result, "/run/agent/result")
	}
	if mounts := runhost.SkillMountsFromContext(ctx); len(mounts) != 0 {
		args = append(args, "--dir", "/run/agent/skills")
		for _, m := range mounts {
			args = append(args, "--ro-bind", m.HostPath, "/run/agent/skills/"+m.Directory)
		}
	}
	args = append(args, "--chdir", "/run/agent/work", "--",
		ompProgramDir+"/bin/bun", "run", "--no-env-file", ompLegacyRunnerDir+"/run.ts", "/run/agent/history",
	)
	cmd := exec.CommandContext(ctx, bwrap, args...)
	cmd.Env = []string{
		"HOME=/run/agent/home", "XDG_CONFIG_HOME=/run/agent/home/config", "XDG_DATA_HOME=/run/agent/home/data",
		"XDG_CACHE_HOME=/run/agent/home/cache", "XDG_STATE_HOME=/run/agent/home/state", "TMPDIR=/tmp",
		"PATH=/opt/agents/omp/bin:/usr/bin:/bin", "LANG=C.UTF-8",
	}
	return cmd
}

// Launch from the bridge namespace so the tool can mount proc for its own
// PID namespace. The Run sandbox never passes its proc or model mounts here.
func isolatedNativeToolCommandAt(hostRunnerDir string) func(context.Context, string, string) *exec.Cmd {
	return func(ctx context.Context, work, toolName string) *exec.Cmd {
		return isolatedNativeToolCommandFor(ctx, bridgeBwrap, ompProgramDir, hostRunnerDir, work, toolName)
	}
}

func isolatedNativeToolCommandFor(ctx context.Context, bwrap, ompDir, hostRunnerDir, work, toolName string) *exec.Cmd {
	return nativeToolSandboxCommandFor(ctx, bwrap, ompDir, hostRunnerDir, work, runhost.IsReadOnlyNativeTool(toolName), toolName == "lsp", false)
}

func isolatedNativeToolWorkerCommandAt(hostRunnerDir string) func(context.Context, string, bool, bool) *exec.Cmd {
	return func(ctx context.Context, work string, readOnly, withNode bool) *exec.Cmd {
		return isolatedNativeToolWorkerCommandFor(ctx, bridgeBwrap, ompProgramDir, hostRunnerDir, work, readOnly, withNode)
	}
}

func isolatedNativeToolWorkerCommandFor(ctx context.Context, bwrap, ompDir, hostRunnerDir, work string, readOnly, withNode bool) *exec.Cmd {
	return nativeToolSandboxCommandFor(ctx, bwrap, ompDir, hostRunnerDir, work, readOnly, withNode, true)
}

func nativeToolSandboxCommandFor(ctx context.Context, bwrap, ompDir, hostRunnerDir, work string, readOnly, withNode, worker bool) *exec.Cmd {
	const entry = ompLegacyRunnerDir + "/native-tools.ts"
	workspaceBind := "--bind"
	if readOnly {
		workspaceBind = "--ro-bind"
	}
	args := append(namespaceArgs(),
		"--unshare-net", "--unshare-ipc", "--disable-userns",
		"--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp",
		"--ro-bind", "/usr/bin", "/usr/bin", "--ro-bind", "/usr/lib", "/usr/lib",
		"--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64", "--symlink", "usr/bin", "/bin",
		"--ro-bind", "/usr/lib64", "/usr/lib64",
		"--ro-bind", filepath.Join(ompDir, "bin", "bun"), ompProgramDir+"/bin/bun",
		"--ro-bind", filepath.Join(ompDir, "node_modules"), ompProgramDir+"/node_modules",
		"--ro-bind", hostRunnerDir, ompLegacyRunnerDir,
		workspaceBind, work, "/run/agent/work",
	)
	if info, err := os.Stat(filepath.Join(hostRunnerDir, "skills")); err == nil && info.IsDir() {
		args = append(args, "--tmpfs", ompLegacyRunnerDir+"/skills")
	}
	if readOnly && withNode {
		args = append(args, "--ro-bind", "/usr/local/bin/node", "/usr/local/bin/node")
	}
	if mounts := runhost.SkillMountsFromContext(ctx); len(mounts) != 0 {
		args = append(args, "--dir", "/run/agent/skills")
		for _, m := range mounts {
			args = append(args, "--ro-bind", m.HostPath, "/run/agent/skills/"+m.Directory)
		}
	}
	args = append(args,
		"--chdir", "/run/agent/work", "--",
		ompProgramDir+"/bin/bun", "run", "--no-env-file", entry,
	)
	if worker {
		args = append(args, "--worker")
	}
	cmd := exec.CommandContext(ctx, bwrap, args...)
	cmd.Env = []string{
		"HOME=/tmp", "TMPDIR=/tmp", "LANG=C.UTF-8", "PATH=/usr/bin:/bin",
		"XDG_CONFIG_HOME=/tmp/config", "XDG_DATA_HOME=/tmp/data",
		"XDG_CACHE_HOME=/tmp/cache", "XDG_STATE_HOME=/tmp/state",
	}
	return cmd
}

func ompArgs(opts ompStart) ([]string, error) {
	mode := opts.Mode
	switch mode {
	case "", "full":
		mode = "yolo"
	case "write":
	case "ask":
		mode = "always-ask"
	default:
		return nil, fmt.Errorf("unsupported OMP mode")
	}
	args := []string{"--mode", "rpc-ui", "--approval-mode", mode, "--extension", ompExtension}
	for _, arg := range [...]struct{ flag, value string }{
		{"--smol", opts.Smol}, {"--slow", opts.Slow}, {"--plan", opts.Plan},
		{"--model", opts.Model}, {"--thinking", opts.Thinking},
	} {
		if arg.value == "" {
			continue
		}
		if strings.HasPrefix(arg.value, "-") || strings.ContainsRune(arg.value, 0) {
			return nil, fmt.Errorf("invalid OMP value for %s", arg.flag)
		}
		args = append(args, arg.flag, arg.value)
	}
	if opts.NoSession && opts.SessionFile != "" {
		return nil, fmt.Errorf("OMP sessionFile conflicts with noSession")
	}
	if opts.NoSession {
		args = append(args, "--no-session")
	} else if opts.SessionFile != "" {
		path, err := ompSessionFile(opts.SessionFile)
		if err != nil {
			return nil, err
		}
		args = append(args, "--session", path)
	}
	if opts.NoSkills {
		args = append(args, "--no-skills")
	}
	if opts.NoTitle {
		args = append(args, "--no-title")
	}
	if opts.AppendSystemPrompt != "" {
		if strings.ContainsRune(opts.AppendSystemPrompt, 0) {
			return nil, fmt.Errorf("invalid OMP value for --append-system-prompt")
		}
		args = append(args, "--append-system-prompt="+opts.AppendSystemPrompt)
	}
	return args, nil
}

func ompSessionFile(path string) (string, error) {
	if !filepath.IsAbs(path) || filepath.Ext(path) != ".jsonl" {
		return "", fmt.Errorf("OMP sessionFile must be an absolute native .jsonl file")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve OMP sessionFile: %w", err)
	}
	for _, state := range [...]string{"/var/lib/omp-state/sessions", "/var/lib/omp-state/custom-session-files"} {
		rel, err := filepath.Rel(state, resolved)
		if err == nil && filepath.IsLocal(rel) {
			if info, err := os.Stat(resolved); err == nil && info.Mode().IsRegular() {
				return resolved, nil
			}
		}
	}
	return "", fmt.Errorf("OMP sessionFile must be a file in Worker native session state")
}

func childEnv() []string {
	// Deployment-local values only. Keep TLS, IPC and Paseo identity out of exec.
	env := []string{"PATH=/opt/agents/codex/node_modules/.bin:/opt/agents/omp/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	for _, name := range [...]string{
		"HOME", "USER", "LOGNAME", "SHELL", "LANG", "LC_ALL", "LC_CTYPE", "TZ", "TMPDIR",
		"XDG_DATA_HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "CODEX_HOME",
		"OMP_PROFILE", "PI_PROFILE", "PI_CONFIG_DIR", "PI_CODING_AGENT_DIR",
		"OPENAI_API_KEY", "OPENAI_BASE_URL", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL",
		"GEMINI_API_KEY", "GOOGLE_API_KEY", "GITHUB_COPILOT_TOKEN", "AZURE_OPENAI_API_KEY", "AZURE_OPENAI_ENDPOINT",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS", "PLATFORM_LARK_EXPECTED_REVISION",
	} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	return env
}
