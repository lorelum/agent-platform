//go:build linux

package workerbridge

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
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
	"time"

	"github.com/lorelum/agent-platform/internal/workerbridge/pgreap"
	"golang.org/x/sys/unix"
)

const (
	codexActivityStreamHeader = "X-AP-Terminal-Activity-Stream"
	codexActivityMode         = "codex-activity-v1"
	codexActivityBoundMode    = "codex-activity-bound-v1"
	codexActivityHeader       = "X-AP-Terminal-Codex-Activity"
	codexActivityConfig       = terminalHome + "/codex"
	codexActivityAgent        = "/opt/agents/codex"
	codexActivityBinDir       = codexActivityAgent + "/node_modules/.bin"
	codexActivityTool         = "/opt/paseo-terminal/codex-activity.ts"
	codexActivityPolicy       = "/opt/paseo-terminal/codex-activity-pty.ts"
	codexActivityStock        = "/opt/paseo-terminal/stock-hooks"
	codexActivitySocket       = terminalHome + "/activity.sock"
	codexActivityHooks        = "/v1/terminal/codex-hooks"
	codexActivityEvents       = "/v1/terminal/activity"
)

var activityTerminalID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)
var activityBindingPath = regexp.MustCompile(`^pty-[0-9]+/activity/[A-Za-z0-9_-]{1,80}$`)

type terminalActivityReport struct {
	TerminalID string `json:"terminalId"`
	Token      string `json:"token"`
	State      string `json:"state"`
}

type terminalActivityBinding struct {
	TerminalID string `json:"terminalId"`
	Token      string `json:"token"`
	Epoch      string `json:"epoch"`
}

type terminalActivityStream struct {
	stop    chan struct{}
	reports chan terminalActivityReport
}

func startTerminalActivityIngress(b *terminalBroker) (*http.Server, error) {
	for _, asset := range [...]string{
		terminalAsset,
		terminalPTYPolicy,
		codexActivityPolicy,
		codexActivityStock + "/package.json",
		codexActivityStock + "/terminal/agent-hooks/agent-hook-installer.js",
		codexActivityStock + "/terminal/agent-hooks/codex/codex.js",
		codexActivityStock + "/terminal/agent-hooks/codex/codex-settings.js",
		codexActivityStock + "/server/private-files.js",
	} {
		if info, err := os.Stat(asset); err != nil || !info.Mode().IsRegular() {
			return nil, errors.New("Codex terminal activity asset unavailable")
		}
	}
	if unix.Access(terminalShell, unix.X_OK) != nil || unix.Access(codexActivityTool, unix.X_OK) != nil ||
		!codexActivityProgramAvailable() {
		return nil, errors.New("Codex terminal activity executable unavailable")
	}
	if err := os.MkdirAll(terminalHome, 0700); err != nil {
		return nil, err
	}
	if err := os.Remove(codexActivityConfig + "/enabled"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := os.Remove(codexActivitySocket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	listener, err := net.Listen("unix", codexActivitySocket)
	if err != nil {
		return nil, err
	}
	server := &http.Server{
		Handler: http.HandlerFunc(b.receiveTerminalActivity),
		ReadTimeout: time.Second, WriteTimeout: time.Second, MaxHeaderBytes: 1024,
	}
	go func() { _ = server.Serve(listener) }()
	return server, nil
}

func codexActivityProgramAvailable() bool {
	root, err := filepath.EvalSymlinks(codexActivityAgent)
	if err != nil || root != codexActivityAgent {
		return false
	}
	var stat unix.Statfs_t
	if unix.Statfs(root, &stat) != nil || stat.Flags&unix.ST_RDONLY == 0 {
		return false
	}
	program, err := filepath.EvalSymlinks(codexActivityBinDir + "/codex")
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, program)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return false
	}
	info, err := os.Stat(program)
	return err == nil && info.Mode().IsRegular() && unix.Access(program, unix.X_OK) == nil &&
		unix.Statfs(program, &stat) == nil && stat.Flags&unix.ST_RDONLY != 0
}

// An explicit Host setting installs stock Hooks into the Worker user's Codex config.
func (b *terminalBroker) serveCodexActivitySetting(w http.ResponseWriter, r *http.Request) {
	if !b.activityAvailable {
		http.NotFound(w, r)
		return
	}
	if r.ContentLength != 0 {
		http.Error(w, "Unexpected settings body", http.StatusBadRequest)
		return
	}
	if (r.Method == http.MethodPut || r.Method == http.MethodDelete) && r.Header.Get(terminalLaunchHeader) != terminalLaunch {
		http.Error(w, "Native Worker terminal negotiation required", http.StatusPreconditionFailed)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.Method == http.MethodHead {
		w.Header().Set(codexActivityHeader, codexActivityMode)
		if b.activityEpoch != "" {
			w.Header().Set("X-AP-Terminal-Codex-Hooks", "enabled")
		} else {
			w.Header().Set("X-AP-Terminal-Codex-Hooks", "disabled")
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var action string
	switch r.Method {
	case http.MethodPut:
		action = "install"
	case http.MethodDelete:
		action = "uninstall"
		// Revoke reports even if removal is uncertain. A subsequent enable uses
		// a new epoch, so an older PTY cannot revive its binding.
		b.activityEpoch = ""
		b.closeActivityStream()
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if err := b.configureCodexActivity(r.Context(), action); err != nil {
		http.Error(w, "Codex terminal hooks not confirmed", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (b *terminalBroker) configureCodexActivity(ctx context.Context, action string) error {
	if err := os.Mkdir(codexActivityConfig, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	root, err := os.Lstat(codexActivityConfig)
	if err != nil || !root.IsDir() {
		return errors.New("unsafe Codex terminal activity root")
	}
	if action == "uninstall" {
		if err := os.Remove(codexActivityConfig + "/enabled"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/local/bin/node", codexActivityTool, action)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C.UTF-8"}
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Env = append(cmd.Env, "HOME="+home)
	}
	if home := os.Getenv("CODEX_HOME"); home != "" {
		cmd.Env = append(cmd.Env, "CODEX_HOME="+home)
	}
	cmd.Dir = "/"
	wait, err := pgreap.StartDirect(cmd)
	if err != nil {
		return fmt.Errorf("start Codex terminal activity configuration: %w", err)
	}
	if err := wait(); err != nil {
		return fmt.Errorf("configure Codex terminal activity: %w", err)
	}
	if action == "install" && b.activityEpoch == "" {
		epoch := rand.Text()
		if err := os.WriteFile(codexActivityConfig+"/enabled", []byte(epoch), 0600); err != nil {
			return err
		}
		b.activityEpoch = epoch
	}
	return nil
}

func (b *terminalBroker) receiveTerminalActivity(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/activity" || r.URL.RawQuery != "" {
		http.NotFound(w, r)
		return
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512))
	decoder.DisallowUnknownFields()
	var report terminalActivityReport
	if decoder.Decode(&report) != nil || decoder.Decode(new(any)) != io.EOF ||
		!activityTerminalID.MatchString(report.TerminalID) || !terminalSecretPattern.MatchString(report.Token) ||
		(report.State != "running" && report.State != "idle" && report.State != "needs-input") {
		http.Error(w, "Invalid terminal activity", http.StatusBadRequest)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.process
	if b.activityEpoch == "" || p == nil {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	data, err := os.ReadFile(filepath.Join(p.home, "activity", report.TerminalID))
	var binding terminalActivityBinding
	if err != nil || json.Unmarshal(data, &binding) != nil || binding.TerminalID != report.TerminalID ||
		binding.Epoch != b.activityEpoch || subtle.ConstantTimeCompare([]byte(binding.Token), []byte(report.Token)) != 1 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if b.activityStream != nil && b.controller != nil {
		select {
		case b.activityStream.reports <- report:
			w.WriteHeader(http.StatusNoContent)
			return
		default:
		}
	}
	w.WriteHeader(http.StatusServiceUnavailable)
}

func (b *terminalBroker) serveTerminalActivityStream(w http.ResponseWriter, r *http.Request) {
	if !b.activityAvailable {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet || r.ContentLength != 0 {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	b.mu.Lock()
	if b.controller == nil {
		b.mu.Unlock()
		w.WriteHeader(http.StatusConflict)
		return
	}
	if subtle.ConstantTimeCompare([]byte(b.activityStreamKey), []byte(r.Header.Get(codexActivityStreamHeader))) != 1 {
		b.mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if b.activityEpoch == "" {
		b.mu.Unlock()
		w.WriteHeader(http.StatusConflict)
		return
	}
	b.closeActivityStream()
	stream := &terminalActivityStream{
		stop: make(chan struct{}), reports: make(chan terminalActivityReport, 32),
	}
	b.activityStream = stream
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.activityStream == stream {
			b.closeActivityStream()
		}
	}()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/x-ndjson")
	rc := http.NewResponseController(w)
	w.WriteHeader(http.StatusOK)
	if rc.Flush() != nil || rc.SetWriteDeadline(time.Time{}) != nil {
		return
	}
	encoder := json.NewEncoder(w)
	for {
		select {
		case <-stream.stop:
			return
		case <-r.Context().Done():
			return
		case report := <-stream.reports:
			select {
			case <-stream.stop:
				return
			default:
			}
			if rc.SetWriteDeadline(time.Now().Add(time.Second)) != nil ||
				encoder.Encode(report) != nil || rc.Flush() != nil || rc.SetWriteDeadline(time.Time{}) != nil {
				return
			}
		}
	}
}

// Must hold terminalBroker.mu.
func (b *terminalBroker) closeActivityStream() {
	if b.activityStream != nil {
		close(b.activityStream.stop)
		b.activityStream = nil
	}
}

func validateCodexActivityBinding(bindingPath string) error {
	if !codexActivityProgramAvailable() {
		return errors.New("read-only Codex terminal program unavailable")
	}
	id := os.Getenv("PASEO_TERMINAL_ID")
	relative, err := filepath.Rel(terminalHome, bindingPath)
	if err != nil || !activityTerminalID.MatchString(id) || filepath.Base(bindingPath) != id ||
		!activityBindingPath.MatchString(relative) || bindingPath != filepath.Join(terminalHome, relative) {
		return errors.New("missing trusted Codex terminal activity binding")
	}
	data, err := os.ReadFile(bindingPath)
	var binding terminalActivityBinding
	epoch, epochErr := os.ReadFile(codexActivityConfig + "/enabled")
	if err != nil || epochErr != nil || json.Unmarshal(data, &binding) != nil ||
		binding.TerminalID != id || !terminalSecretPattern.MatchString(binding.Token) ||
		binding.Epoch == "" || binding.Epoch != string(epoch) {
		return errors.New("inactive Codex terminal activity binding")
	}
	return nil
}
