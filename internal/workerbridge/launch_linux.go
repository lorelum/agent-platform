package workerbridge

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	bridgeBwrap    = "/usr/libexec/worker-bridge/bwrap"
	codexBinary    = "/opt/agents/codex/node_modules/.bin/codex"
	ompBinary      = "/opt/agents/omp/bin/omp"
	ompExtension   = "/opt/paseo-worker-assets/paseo-background-work.mjs"
	customOMPEntry = "/opt/agents/omp/custom-agent/runtime/worker.ts"
	workspace      = "/workspace"
)

var customOMPID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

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
	if req.Launch != "omp-custom-agent" && req.CustomOMP != nil {
		return nil, fmt.Errorf("custom OMP options on a different launch")
	}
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
	case "omp-custom-agent":
		ref := req.CustomOMP
		if req.Codex != nil || req.OMP != nil || ref == nil || !customOMPID.MatchString(ref.ConfigID) ||
			ref.Revision < 1 || ref.Revision > 1<<53-1 || !validWriterKey(req.writerKey) {
			return nil, fmt.Errorf("invalid custom OMP launch")
		}
		cmd = exec.Command("/opt/agents/omp/bin/bun", customOMPEntry, req.writerKey, ref.ConfigID, strconv.FormatInt(ref.Revision, 10))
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
	if req.Launch == "omp-custom-agent" {
		return namespaceCommand(bridgeBwrap, cmd, "--tmpfs", "/tmp"), nil
	}
	return namespaceCommand(bridgeBwrap, cmd), nil
}

func namespaceCommand(bwrap string, native *exec.Cmd, mounts ...string) *exec.Cmd {
	args := []string{
		"--unshare-user", "--unshare-pid", "--die-with-parent", "--dev-bind", "/", "/",
		"--tmpfs", "/etc/worker-bridge", "--tmpfs", "/etc/ipc",
		// The stock CLI stores its client ID under HOME. Keep the cache private to this launch.
		"--perms", "0700", "--tmpfs", "/root/.paseo",
		"--tmpfs", terminalHome, "--proc", "/proc",
	}
	args = append(args, mounts...)
	args = append(args, "--")
	cmd := exec.Command(bwrap, append(args, native.Args...)...)
	cmd.Dir, cmd.Env = native.Dir, native.Env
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
