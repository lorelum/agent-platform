package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

type testEnvironment struct {
	facts  mcp.Facts
	locked bool
}

func (e *testEnvironment) WaitLock(context.Context, string) (func(), error) {
	e.locked = true
	return func() { e.locked = false }, nil
}
func (e *testEnvironment) MCPFacts(context.Context, string) (mcp.Facts, error) { return e.facts, nil }

type testRuntime struct {
	call func(context.Context, string, string, any) (json.RawMessage, error)
}

func (r testRuntime) Call(ctx context.Context, id, method string, req any) (json.RawMessage, error) {
	return r.call(ctx, id, method, req)
}
func TestApplyRejectsInvalidAndUnavailableTargetsBeforeDispatch(t *testing.T) {
	for _, tc := range []struct {
		agent              string
		request            Request
		running, installed bool
	}{
		{"other", Request{Action: "uninstall", Target: "plugin", Confirmed: true}, true, true},
		{"omp", Request{Action: "trust", Key: "key", CurrentHash: "hash", Confirmed: true}, true, true},
		{"omp", Request{Action: "enable", Key: "key", CurrentHash: "hash", Confirmed: true}, true, true},
		{"codex", Request{Action: "disable", Key: "key", CurrentHash: "hash"}, true, true},
		{"codex", Request{Action: "enable", Key: "key", Confirmed: true}, true, true},
		{"codex", Request{Action: "uninstall", Target: "plugin"}, true, true},
		{"codex", Request{Action: "uninstall", Target: "plugin", Key: "key", Confirmed: true}, true, true},
		{"codex", Request{Action: "uninstall", Target: "plugin", Confirmed: true}, false, true},
		{"codex", Request{Action: "uninstall", Target: "plugin", Confirmed: true}, true, false},
		{"codex", Request{Action: "install", Target: "probe@native", Confirmed: true}, true, true},
		{"codex", Request{Action: "update", Target: "probe@native", Confirmed: true}, true, true},
		{"omp", Request{Action: "update-marketplace", Target: "native", Confirmed: true}, true, true},
	} {
		env := &testEnvironment{facts: mcp.Facts{Running: tc.running, Agents: map[string]bool{tc.agent: tc.installed}}}
		s := New(testRuntime{call: func(context.Context, string, string, any) (json.RawMessage, error) {
			t.Fatal("invalid request dispatched")
			return nil, nil
		}}, env)
		if _, err := s.Apply(context.Background(), "worker", tc.agent, tc.request); err == nil {
			t.Fatal("invalid target accepted")
		}
	}
}
func TestApplyUncertainOutcomeNeverRedispatchesOrLeaksErrors(t *testing.T) {
	for _, raw := range []string{"", `{}`, `{"status":"completed","native":"unknown","persistence":"succeeded","effect":"new-session"}`} {
		calls := 0
		env := &testEnvironment{facts: mcp.Facts{Running: true, Agents: map[string]bool{"codex": true}}}
		s := New(testRuntime{call: func(ctx context.Context, id, method string, req any) (json.RawMessage, error) {
			calls++
			if !env.locked || method != "plugins/apply" || id != "worker" || ctx.Err() != nil {
				t.Fatal("dispatch contract violated")
			}
			if raw == "" {
				return nil, errors.New("secret-token")
			}
			return json.RawMessage(raw), nil
		}}, env)
		out, err := s.Apply(context.Background(), "worker", "codex", Request{Action: "uninstall", Target: "plugin", Confirmed: true})
		if err != nil || calls != 1 || out.Status != "unknown" || out.Native != "unknown" || out.Persistence != "unknown" || strings.Contains(out.Reason, "secret-token") {
			t.Fatalf("unexpected uncertain result: %+v, %v, calls=%d", out, err, calls)
		}
	}
}
func TestReadsDoNotConvertTransportErrorsToSuccess(t *testing.T) {
	env := &testEnvironment{facts: mcp.Facts{Running: true, Agents: map[string]bool{"codex": true}}}
	s := New(testRuntime{call: func(context.Context, string, string, any) (json.RawMessage, error) {
		return nil, errors.New("secret-token")
	}}, env)
	if _, err := s.List(context.Background(), "worker", "codex"); !errors.Is(err, apperr.ErrConflict) || strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("unsafe inventory error: %v", err)
	}
	if _, err := s.Review(context.Background(), "worker", "codex", ReviewRequest{Key: "key", CurrentHash: "hash"}); !errors.Is(err, apperr.ErrConflict) || strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("unsafe review error: %v", err)
	}
}
func TestCodexHookToggleAcceptsExactConfirmedIdentity(t *testing.T) {
	req := Request{Action: "enable", Key: "native-key", CurrentHash: "native-hash", Confirmed: true}
	if err := validate("codex", req); err != nil {
		t.Fatalf("confirmed enable rejected: %v", err)
	}
	req.Action = "disable"
	if err := validate("codex", req); err != nil {
		t.Fatalf("confirmed disable rejected: %v", err)
	}
}

func TestPluginLifecycleUsesPluginIdentityNotHookIdentity(t *testing.T) {
	for _, agent := range []string{"codex", "omp"} {
		actions := []string{"plugin-enable", "plugin-disable"}
		if agent == "codex" {
			actions = append(actions, "update-marketplace")
		} else {
			actions = append(actions, "update")
		}
		for _, action := range actions {
			if err := validate(agent, Request{Action: action, Target: "probe@market", Confirmed: true}); err != nil {
				t.Fatalf("%s %s: %v", agent, action, err)
			}
			if err := validate(agent, Request{Action: action, Key: "hook", CurrentHash: "hash", Confirmed: true}); err == nil {
				t.Fatalf("%s %s accepted Hook identity", agent, action)
			}
		}
	}
}
