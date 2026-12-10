//go:build linux

package runhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
)

const maxNativeResult = 4 << 20

func (h *Host) executeNativeTool(ctx context.Context, state string, m wire.Manifest, frame runnerFrame) runnerToolReply {
	reply := runnerToolReply{Action: "native_result", CallID: frame.CallID}
	if !slices.Contains(m.NativeTools, frame.ToolName) {
		reply.Error = "tool_not_selected"
		return reply
	}
	arguments := bytes.TrimSpace(frame.Arguments)
	if len(arguments) == 0 || arguments[0] != '{' || !json.Valid(arguments) || len(arguments) > wire.MaxEventBytes {
		reply.Error = wire.RunCommandInvalid
		return reply
	}
	if frame.ToolName == "web_search" {
		return executeWebSearch(ctx, reply, arguments)
	}
	reply.Error = "Native tool executor unavailable"
	input, err := json.Marshal(struct {
		Name       string          `json:"name"`
		ToolCallID string          `json:"toolCallId"`
		Params     json.RawMessage `json:"params"`
	}{frame.ToolName, frame.CallID, arguments})
	if err != nil {
		return reply
	}
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	cmd := h.nativeCommand(ctx, filepath.Join(state, "work"), frame.ToolName)
	cmd.Stdin = bytes.NewReader(input)
	cmd.WaitDelay = 2 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		log.Printf("agent-run native executor failure=pipe")
		return reply
	}
	if err := cmd.Start(); err != nil {
		log.Printf("agent-run native executor failure=start")
		return reply
	}
	// Child diagnostics can contain filesystem paths or tool input. Persist
	// only the exit category and bound the single JSON response.
	output, readErr := io.ReadAll(io.LimitReader(stdout, maxNativeResult+1))
	if readErr != nil || len(output) > maxNativeResult {
		cancel()
		_ = cmd.Wait()
		log.Printf("agent-run native executor failure=output")
		return reply
	}
	if err := cmd.Wait(); err != nil {
		var exit *exec.ExitError
		switch {
		case ctx.Err() != nil:
			log.Printf("agent-run native executor failure=cancelled")
		case errors.As(err, &exit):
			log.Printf("agent-run native executor failure=exit code=%d", exit.ExitCode())
		default:
			log.Printf("agent-run native executor failure=wait")
		}
		return reply
	}
	if !json.Valid(output) {
		log.Printf("agent-run native executor failure=invalid_response")
		return reply
	}
	reply.Error, reply.Result = "", string(output)
	return reply
}
