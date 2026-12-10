//go:build linux

package runhost

import (
	"context"
	"os/exec"
	"testing"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
)

func TestNativeToolRejectsUnselectedOrInvalidCalls(t *testing.T) {
	h := &Host{nativeCommand: func(context.Context, string, string) *exec.Cmd {
		t.Fatal("rejected native call launched the executor")
		return nil
	}}
	m := wire.Manifest{NativeTools: []string{"read"}}
	for _, test := range []struct{ name, args, want string }{
		{"bash", `{"command":"true"}`, "tool_not_selected"},
		{"read", `[]`, wire.RunCommandInvalid},
	} {
		t.Run(test.name, func(t *testing.T) {
			reply := h.executeNativeTool(t.Context(), t.TempDir(), m, runnerFrame{
				CallID: "fixture-call", ToolName: test.name, Arguments: []byte(test.args),
			})
			if reply.Error != test.want {
				t.Fatalf("failure = %q, want %q", reply.Error, test.want)
			}
		})
	}
}
