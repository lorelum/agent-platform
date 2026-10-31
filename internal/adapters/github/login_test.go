package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/assembly/connections"
)

// This subprocess fixture exercises real exec/kill/wait and directory isolation,
// not GitHub's native OAuth protocol. No actual gh success is claimed by it.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "auth" {
		os.Exit(loginProcessFixture())
	}
	os.Exit(m.Run())
}
func loginProcessFixture() int {
	dir := os.Getenv("GH_CONFIG_DIR")
	if dir == "" || os.Getenv("HOME") != dir || os.Getenv("GH_TOKEN") != "" || os.Getenv("GITHUB_TOKEN") != "" || os.Getenv("DBUS_SESSION_BUS_ADDRESS") != "" {
		return 21
	}
	if len(os.Args) > 2 && os.Args[2] == "token" {
		token, err := os.ReadFile(filepath.Join(dir, "hosts.yml"))
		if err != nil {
			return 22
		}
		fmt.Print(string(token))
		return 0
	}
	root := filepath.Dir(dir)
	marker, _ := json.Marshal(struct {
		PID int
		Dir string
	}{os.Getpid(), dir})
	if err := os.WriteFile(filepath.Join(root, filepath.Base(dir)+".started"), marker, 0600); err != nil {
		return 23
	}
	fmt.Fprintln(os.Stderr, "device_code=never-forward-this")
	fmt.Fprintln(os.Stderr, "! First copy your one-time code: ABCD-1234")
	fmt.Fprintln(os.Stderr, verificationLine)
	// Block until cancelled, or a parent-controlled completion file appears.
	for {
		if _, err := os.Stat(filepath.Join(root, "complete")); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	token := "synthetic-process-token"
	if _, err := os.Stat(filepath.Join(root, "oversized")); err == nil {
		token = strings.Repeat("x", 8193)
	}
	if err := os.WriteFile(filepath.Join(dir, "hosts.yml"), []byte(token), 0600); err != nil {
		return 24
	}
	if _, err := os.Stat(filepath.Join(root, "fail")); err == nil {
		return 25
	}
	return 0
}

func fixtureLogin(t *testing.T) *Login {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return &Login{path: executable, root: t.TempDir()}
}
func receiveCode(t *testing.T, code <-chan connections.DeviceCode) connections.DeviceCode {
	t.Helper()
	select {
	case got := <-code:
		return got
	case <-time.After(10 * time.Second):
		t.Fatal("fixture process did not publish code")
	}
	return connections.DeviceCode{}
}
func attemptDirectories(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var directories []string
	for _, e := range entries {
		if e.IsDir() {
			directories = append(directories, e.Name())
		}
	}
	return directories
}

func TestLoginProcessIsolationCancellationAndCleanup(t *testing.T) {
	l := fixtureLogin(t)
	t.Setenv("GH_TOKEN", "synthetic-inherited")
	t.Setenv("GITHUB_TOKEN", "synthetic-inherited")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "synthetic-keyring")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	codes := make(chan connections.DeviceCode, 8)
	results := make(chan error, 2)
	for range 2 {
		go func() { _, err := l.Login(ctx, func(c connections.DeviceCode) { codes <- c }); results <- err }()
	}
	for range 2 {
		code := receiveCode(t, codes)
		if code.UserCode != "ABCD-1234" || code.VerificationURI != "https://github.com/login/device" {
			t.Fatal("wrong browser challenge", code)
		}
	}
	directories := attemptDirectories(t, l.root)
	if len(directories) != 2 || directories[0] == directories[1] {
		t.Fatal("attempts shared a login directory", directories)
	}
	var pids []int
	for _, dir := range directories {
		marker, err := os.ReadFile(filepath.Join(l.root, dir+".started"))
		if err != nil {
			t.Fatal(err)
		}
		var process struct {
			PID int
			Dir string
		}
		if err := json.Unmarshal(marker, &process); err != nil {
			t.Fatal(err)
		}
		if process.Dir != filepath.Join(l.root, dir) {
			t.Fatal("login escaped its directory")
		}
		pids = append(pids, process.PID)
		if _, err := os.Stat(filepath.Join(l.root, dir, "hosts.yml")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("attempt observed another login's credential")
		}
	}
	cancel()
	for range 2 {
		select {
		case err := <-results:
			if err == nil {
				t.Fatal("cancelled process succeeded")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("cancelled process did not stop")
		}
	}
	if dirs := attemptDirectories(t, l.root); len(dirs) != 0 {
		t.Fatal("cancelled login directories survived", dirs)
	}
	if runtime.GOOS == "linux" {
		for _, pid := range pids {
			process, err := os.FindProcess(pid)
			if err == nil && process.Signal(syscall.Signal(0)) == nil {
				t.Fatal("cancelled subprocess survived", pid)
			}
		}
	}
}

func TestLoginCompletedProcessExtractsTokenThenRemovesLoginDatabase(t *testing.T) {
	l := fixtureLogin(t)
	if err := os.WriteFile(filepath.Join(l.root, "complete"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	token, err := l.Login(ctx, func(connections.DeviceCode) {})
	if err != nil || token != "synthetic-process-token" {
		t.Fatal("process result lost", err)
	}
	if dirs := attemptDirectories(t, l.root); len(dirs) != 0 {
		t.Fatal("completed login left credential database", dirs)
	}
}

func TestFailedLoginProcessDoesNotReturnTokenOrRetainDatabase(t *testing.T) {
	l := fixtureLogin(t)
	for _, file := range []string{"complete", "fail"} {
		if err := os.WriteFile(filepath.Join(l.root, file), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	token, err := l.Login(ctx, func(connections.DeviceCode) {})
	if err == nil || token != "" {
		t.Fatal("failed native process returned credential")
	}
	if dirs := attemptDirectories(t, l.root); len(dirs) != 0 {
		t.Fatal("failed login left database", dirs)
	}
}

func TestOversizedNativeTokenIsRejectedAndLoginDatabaseRemoved(t *testing.T) {
	l := fixtureLogin(t)
	for _, file := range []string{"complete", "oversized"} {
		if err := os.WriteFile(filepath.Join(l.root, file), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	token, err := l.Login(ctx, func(connections.DeviceCode) {})
	if err == nil || token != "" {
		t.Fatal("oversized native output returned a credential")
	}
	if dirs := attemptDirectories(t, l.root); len(dirs) != 0 {
		t.Fatal("rejected native output left a login database", dirs)
	}
}

func TestLoginDeadlineStopsProcessAndCleansDirectory(t *testing.T) {
	l := fixtureLogin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	codes := make(chan connections.DeviceCode, 4)
	result := make(chan error, 1)
	go func() { _, err := l.Login(ctx, func(c connections.DeviceCode) { codes <- c }); result <- err }()
	receiveCode(t, codes)
	select {
	case err := <-result:
		if err == nil || ctx.Err() != context.DeadlineExceeded {
			t.Fatal("deadline did not terminate login", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("expired login did not stop")
	}
	if dirs := attemptDirectories(t, l.root); len(dirs) != 0 {
		t.Fatal("expired login left directory", dirs)
	}
}

func TestOnlyFixedNativeChallengeReachesBrowser(t *testing.T) {
	var codes []connections.DeviceCode
	writer := &loginOutput{publish: func(c connections.DeviceCode) { codes = append(codes, c) }}
	for _, chunk := range []string{"device_code=secret\naccess_token=secret\n", strings.Repeat("x", 8192) + "\n", "! First copy your one-time co", "de: ABCD-1234\n", "Open this URL to continue in your web browser: https://evil.invalid/login\n", verificationLine + "\n"} {
		_, _ = writer.Write([]byte(chunk))
	}
	if len(codes) != 1 || codes[0].UserCode != "ABCD-1234" || codes[0].VerificationURI != "https://github.com/login/device" {
		t.Fatal("unsafe or partial challenge emitted", codes)
	}
}
