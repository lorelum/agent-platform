//go:build linux

package workerbridge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestTerminalRejectsStalePodBeforeActivation(t *testing.T) {
	broker := &terminalBroker{ctx: context.Background(), workerID: "ctr-current", uid: "pod-current"}
	for _, uid := range []string{"pod-old", "pod-current"} {
		req := httptest.NewRequest(http.MethodGet, "https://worker/v1/terminal", nil)
		req.Header.Set("X-AP-Worker-ID", "ctr-current")
		req.Header.Set("X-AP-Pod-UID", uid)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", terminalUpgrade)
		status := http.StatusNotFound
		if uid != broker.uid {
			req.Header.Set("X-AP-Terminal-Start", "1")
			status = http.StatusForbidden
		}
		reply := httptest.NewRecorder()
		broker.ServeHTTP(reply, req)
		if reply.Header().Get(terminalLaunchHeader) != "" {
			t.Fatal("an unaccepted upgrade advertised launch support")
		}
		if reply.Code != status || broker.process != nil {
			t.Fatalf("%s: status %d, activated %t", uid, reply.Code, broker.process != nil)
		}
	}
}

func TestTerminalIsolatedLaunchOptions(t *testing.T) {
	mode := "--" + terminalLaunch
	argv := []string{"./wrap", "--", "/bin/printf", "%s", "one argument; $(literal)"}
	env, got, err := terminalLaunchOptions(append([]string{mode, "PROFILE_FLAG=--name=a b", "--"}, argv...))
	if err != nil || !slices.Equal(env, []string{"--setenv", "PROFILE_FLAG", "--name=a b"}) || !slices.Equal(got, argv) {
		t.Fatalf("launch lost argv or env boundaries: %v, %v, %v", env, got, err)
	}
	defaultShell := []string{"/bin/bash", "--noprofile", "--norc", "-i"}
	for _, args := range [][]string{nil, {mode, "PROFILE_FLAG=", "--"}} {
		if _, got, err := terminalLaunchOptions(args); err != nil || !slices.Equal(got, defaultShell) {
			t.Fatalf("default shell changed: %v, %v", got, err)
		}
	}
	for _, tt := range []struct {
		name string
		args []string
	}{
		{"unknown mode", []string{"--real-agent", "--"}},
		{"missing separator", []string{mode, "PROFILE_FLAG=value"}},
		{"reserved key", []string{mode, "PASEO_TERMINAL_ID=forged", "--"}},
		{"duplicate key", []string{mode, "A=a", "A=b", "--"}},
		{"invalid name", []string{mode, "1A=a", "--"}},
		{"invalid command", []string{mode, "--", "--bind"}},
		{"NUL", []string{mode, "--", "printf", "a\x00b"}},
		{"byte limit", []string{mode, "A=" + strings.Repeat("字", terminalLaunchBytes/2), "--"}},
		{"argv limit", append([]string{mode, "--", "printf"}, make([]string, terminalLaunchArgv)...)},
		{"env limit", append(append([]string{mode}, make([]string, terminalLaunchEnv+1)...), "--")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, _, err := terminalLaunchOptions(tt.args); err == nil {
				t.Fatal("invalid launch accepted")
			}
		})
	}
}

func TestTerminalRootProfileConsumesSelector(t *testing.T) {
	env, _, err := terminalLaunchOptions([]string{
		"--" + terminalLaunch, "BEFORE=1", "AP_TERMINAL_ROOT=1", "AFTER=2", "--",
	})
	if err != nil {
		t.Fatal(err)
	}
	root, env, err := terminalRootProfile(env)
	if err != nil || !root || !slices.Equal(env, []string{"--setenv", "BEFORE", "1", "--setenv", "AFTER", "2"}) {
		t.Fatalf("root selector or profile environment was not handled: %v, %v, %v", root, env, err)
	}
	if root, _, err := terminalRootProfile([]string{"--setenv", "AP_TERMINAL_ROOT", "true"}); root || err == nil {
		t.Fatal("invalid root selector did not fail closed")
	}
}
