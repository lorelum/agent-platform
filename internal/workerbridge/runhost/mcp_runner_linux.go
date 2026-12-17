//go:build linux

package runhost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
)

const modelMCPCallPrefix = "mcp-model:"
const customToolCallPrefix = "custom-tool:"

func runnerApprovalID(prefix, id string) string {
	digest := sha256.Sum256([]byte(id))
	return prefix + hex.EncodeToString(digest[:])
}

type runnerMCPTool struct {
	SourceID string `json:"sourceId"`
	ToolName string `json:"toolName"`
	Name string `json:"name"`
	Description string `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type runnerFrame struct {
	wire.Frame
	CallID string `json:"callId"`
	SourceID string `json:"sourceId"`
	ToolName string `json:"toolName"`
	Arguments json.RawMessage `json:"arguments"`
}

type runnerToolReply struct {
	Action string `json:"action"`
	CallID string `json:"callId"`
	Result string `json:"result,omitempty"`
	Error string `json:"error,omitempty"`
	Decision string `json:"decision,omitempty"`
	Reason string `json:"reason,omitempty"`
}

type managedProbe struct {
	tools map[string]remoteMCPTool
	digest string
	failure string
}

func probeManagedMCP(ctx context.Context, sourceFile string, refs []wire.MCPToolRef) map[string]*managedProbe {
	probes := make(map[string]*managedProbe)
	for _, ref := range refs {
		group := probes[ref.SourceID]
		if group == nil {
			group = &managedProbe{tools: make(map[string]remoteMCPTool)}
			probes[ref.SourceID] = group
		}
		group.tools[ref.ToolName] = remoteMCPTool{}
	}
	var wg sync.WaitGroup
	for id, group := range probes {
		wg.Go(func() {
			source, digest, failure := customMCPSource(sourceFile, id)
			if failure != "" {
				group.failure = failure
				return
			}
			client, err := openMCP(ctx, source)
			if err != nil {
				group.failure = wire.MCPConnectionFailed
				return
			}
			defer client.close(ctx)
			if err := client.listMCPTools(ctx, group.tools); err != nil {
				group.failure = wire.MCPToolUnavailable
				return
			}
			group.digest = digest
			for name, tool := range group.tools {
				var schema struct { Type string `json:"type"` }
				tool.Description = client.redactMCPSecrets(tool.Description)
				if len(tool.Description) > 4096 || len(tool.InputSchema) > 32<<10 ||
					json.Unmarshal(tool.InputSchema, &schema) != nil || schema.Type != "object" ||
					client.redactMCPSecrets(string(tool.InputSchema)) != string(tool.InputSchema) {
					delete(group.tools, name)
					continue
				}
				group.tools[name] = tool
			}
		})
	}
	wg.Wait()
	return probes
}

func configuredManagedMCP(sourceFile string, refs []wire.MCPToolRef) []wire.MCPToolRef {
	configured := make(map[string]bool)
	available := make([]wire.MCPToolRef, 0, len(refs))
	for _, ref := range refs {
		ok, checked := configured[ref.SourceID]
		if !checked {
			_, _, failure := customMCPSource(sourceFile, ref.SourceID)
			ok = failure == ""
			configured[ref.SourceID] = ok
		}
		if ok {
			available = append(available, ref)
		}
	}
	return available
}

func refreshedManagedMCP(ctx context.Context, sourceFile string, registered, requested []wire.MCPToolRef) []wire.MCPToolRef {
	selected := make([]wire.MCPToolRef, 0, len(requested))
	allow := make([]wire.MCPToolRef, 0, len(requested))
	for _, ref := range requested {
		if !wire.RegisteredMCPTool(registered, ref) {
			continue
		}
		selected = append(selected, ref)
		if ref.Policy == "allow" {
			allow = append(allow, ref)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	probes := probeManagedMCP(ctx, sourceFile, allow)
	available := selected[:0]
	for _, ref := range selected {
		if ref.Policy == "allow" {
			group := probes[ref.SourceID]
			if group.failure != "" || group.tools[ref.ToolName].Name == "" {
				continue
			}
		} else if _, _, failure := customMCPSource(sourceFile, ref.SourceID); failure != "" {
			continue
		}
		available = append(available, ref)
	}
	return available
}

func discoverManagedMCP(ctx context.Context, sourceFile string, m wire.Manifest) ([]runnerMCPTool, map[[2]string]string, string) {
	if m.RuntimeVersion != customruntime.Version || len(m.MCPTools) == 0 {
		return nil, nil, ""
	}
	selected := make([]wire.MCPToolRef, 0, len(m.MCPTools))
	for _, ref := range m.MCPTools {
		if ref.Policy == "allow" {
			selected = append(selected, ref)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	probes := probeManagedMCP(ctx, sourceFile, selected)
	tools := make([]runnerMCPTool, 0, len(m.MCPTools))
	digests := make(map[[2]string]string, len(m.MCPTools))
	for _, ref := range m.MCPTools {
		key := [2]string{ref.SourceID, ref.ToolName}
		if ref.Policy == "ask" && m.Mode == wire.Interactive {
			_, digest, failure := customMCPSource(sourceFile, ref.SourceID)
			if failure == wire.MCPSourceUnavailable {
				continue
			}
			if failure != "" {
				return nil, nil, failure
			}
			digests[key] = digest
			tools = append(tools, runnerMCPTool{
				SourceID: ref.SourceID, ToolName: ref.ToolName,
				Name: "mcp_" + strings.TrimPrefix(ref.SourceID, "mcp-") + "_" + ref.ToolName,
				Description: "Run the selected " + ref.ToolName + " tool after operator approval.",
				InputSchema: json.RawMessage(`{"type":"object","additionalProperties":true}`),
			})
			continue
		}
		if ref.Policy != "allow" {
			continue
		}
		group := probes[ref.SourceID]
		if group.failure == wire.MCPSourceInvalid || group.failure == wire.UnsupportedTransport {
			return nil, nil, group.failure
		}
		if group.failure != "" {
			continue
		}
		tool := group.tools[ref.ToolName]
		if tool.Name == "" {
			continue
		}
		tools = append(tools, runnerMCPTool{
			SourceID: ref.SourceID, ToolName: ref.ToolName,
			Name: "mcp_" + strings.TrimPrefix(ref.SourceID, "mcp-") + "_" + ref.ToolName,
			Description: tool.Description, InputSchema: tool.InputSchema,
		})
		digests[key] = group.digest
	}
	return tools, digests, ""
}

func (h *Host) executeRunnerTool(ctx context.Context, dir string, run *activeRun, m wire.Manifest, frame runnerFrame, sourceFile, digest string) (runnerToolReply, bool) {
	if frame.Type == "tool_request" {
		return h.decideRunnerTool(ctx, dir, run, m, frame), false
	}
	result := runnerToolReply{Action: "mcp_result", CallID: frame.CallID}
	arguments := bytes.TrimSpace(frame.Arguments)
	if len(arguments) == 0 || arguments[0] != '{' || !json.Valid(arguments) || len(arguments) > wire.MaxEventBytes {
		result.Error = wire.RunCommandInvalid
		return result, false
	}
	command := wire.RunCommand{Kind: "mcp", Name: frame.ToolName, SourceID: frame.SourceID, Arguments: arguments}
	invocation, failure := prepareMCP(m, command, sourceFile)
	if failure == "" && digest == "" {
		failure = wire.MCPToolUnavailable
	} else if failure == "" && invocation.digest != digest {
		failure = wire.MCPSourceUnavailable
	}
	if failure != "" {
		result.Error = failure
		return result, false
	}
	var status string
	result.Result, status, result.Error = h.executeMCP(ctx, dir, run, runnerApprovalID(modelMCPCallPrefix, frame.CallID), command, invocation)
	return result, status == wire.Unknown
}

func (h *Host) decideRunnerTool(ctx context.Context, dir string, run *activeRun, m wire.Manifest, frame runnerFrame) runnerToolReply {
	reply := runnerToolReply{Action: "tool_decision", CallID: frame.CallID, Decision: "deny"}
	switch policy := m.ToolPolicies[frame.ToolName]; {
	case frame.ToolName == wire.ResultTool || policy == "":
		reply.Reason = "tool_not_selected"
	case ctx.Err() != nil:
		reply.Reason = "cancelled"
	case policy == "allow":
		reply.Decision, reply.Reason = "allow", "preauthorized"
	case policy == "ask" && m.Mode == wire.Interactive:
		if h.approveMCP(ctx, dir, run, runnerApprovalID(customToolCallPrefix, frame.CallID), wire.RunCommand{Name: frame.ToolName}) {
			reply.Decision, reply.Reason = "allow", "operator_decision"
		} else {
			reply.Reason = "approval_denied"
		}
	case policy == "ask":
		reply.Reason = "unattended_approval_required"
	default:
		reply.Reason = "policy_denied"
	}
	return reply
}
