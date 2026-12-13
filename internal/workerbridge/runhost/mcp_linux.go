//go:build linux

package runhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"path/filepath"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
	"github.com/lorelum/agent-platform/internal/workercontract/mcpprojection"
)

type mcpApproval struct {
	CallID string `json:"callId,omitempty"`
	ToolName string    `json:"toolName"`
	Expires  time.Time `json:"expiresAt"`
	Decision string    `json:"decision,omitempty"`
	Reason   string    `json:"reason,omitempty"`
	done     chan struct{}
}

func mcpCallID(rid string) string { return "mcp:" + rid }

func (h *Host) mcpApprovalPath(rid, callID string) string {
	if callID == mcpCallID(rid) {
		return filepath.Join(h.root, rid, "mcp-approval.json")
	}
	sum := sha256.Sum256([]byte(callID))
	return filepath.Join(h.root, rid, "mcp-approval-"+hex.EncodeToString(sum[:])+".json")
}

// The caller holds Host.mu. Only a persisted, run-bound decision unlocks the call.
func (h *Host) decideMCP(run *activeRun, decision, reason string) error {
	approval := run.mcp
	resolved := *approval
	resolved.Decision, resolved.Reason = decision, reason
	body, _ := json.Marshal(resolved)
	if err := durableWrite(h.mcpApprovalPath(run.RunID, approval.CallID), body); err != nil {
		return err
	}
	approval.Decision, approval.Reason = decision, reason
	defer close(approval.done)
	output, _ := json.Marshal(map[string]string{"decision": decision, "reason": reason})
	return h.appendEventLocked(filepath.Join(h.root, run.RunID), run, wire.Event{
		Type: "permission", ID: approval.CallID, ToolName: approval.ToolName,
		Status: "resolved", Output: output,
	})
}

func (h *Host) mcpPermission(rec record, req wire.Control) int {
	if (req.Decision != "allow" && req.Decision != "deny") || req.Input != "" || req.Reason != "" {
		return http.StatusConflict
	}
	if run := h.active[rec.RunID]; run != nil && run.mcp != nil && run.mcp.CallID == req.CallID && run.mcp.Decision == "" {
		if run.stopping || h.draining || h.ctx.Err() != nil || !time.Now().Before(run.mcp.Expires) {
			return http.StatusConflict
		}
		if err := h.decideMCP(run, req.Decision, "operator_decision"); err != nil {
			run.cancel()
			return http.StatusConflict
		}
	}
	var receipt mcpApproval
	if readBoundedJSON(h.root, rec.RunID+"/"+filepath.Base(h.mcpApprovalPath(rec.RunID, req.CallID)), &receipt) == nil &&
		(receipt.CallID == req.CallID || receipt.CallID == "" && req.CallID == mcpCallID(rec.RunID)) &&
		receipt.Decision == req.Decision && receipt.Reason == "operator_decision" {
		return http.StatusNoContent
	}
	return http.StatusConflict
}

func (h *Host) approveMCP(ctx context.Context, dir string, run *activeRun, callID string, command wire.RunCommand) bool {
	approval := &mcpApproval{CallID: callID, ToolName: command.Name, Expires: time.Now().Add(permissionTimeout).UTC(), done: make(chan struct{})}
	digest := sha256.Sum256(command.Arguments)
	input, _ := json.Marshal(map[string]any{
		"sourceId": command.SourceID, "toolName": command.Name,
		"argumentsSHA256": hex.EncodeToString(digest[:]), "argumentBytes": len(command.Arguments), "expiresAt": approval.Expires,
	})
	h.mu.Lock()
	if run.stopping || h.draining || ctx.Err() != nil {
		h.mu.Unlock()
		return false
	}
	run.mcp = approval
	if err := h.appendEventLocked(dir, run, wire.Event{
		Type: "permission", ID: callID, ToolName: command.Name,
		Status: "pending", Input: input,
	}); err != nil {
		run.mcp = nil
		h.mu.Unlock()
		return false
	}
	h.mu.Unlock()

	timer := time.NewTimer(time.Until(approval.Expires))
	defer timer.Stop()
	reason := "expired"
	select {
	case <-approval.done:
	case <-ctx.Done():
		reason = "cancelled"
	case <-timer.C:
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if approval.Decision == "" {
		if err := h.decideMCP(run, "deny", reason); err != nil {
			run.cancel()
		}
	}
	return approval.Decision == "allow" && !run.stopping && !h.draining && ctx.Err() == nil
}

type mcpInvocation struct {
	source mcpprojection.Source
	digest string
	policy string
	customPath string
}

func prepareMCP(m wire.Manifest, command wire.RunCommand, customPath string) (mcpInvocation, string) {
	policy := ""
	for _, ref := range m.MCPTools {
		if ref.SourceID == command.SourceID && ref.ToolName == command.Name {
			policy = ref.Policy
			break
		}
	}
	switch policy {
	case "deny":
		return mcpInvocation{}, wire.MCPPolicyDenied
	case "ask":
		if m.Mode != wire.Interactive {
			return mcpInvocation{}, wire.MCPApprovalDenied
		}
	case "allow":
	default:
		return mcpInvocation{}, wire.MCPToolNotSelected
	}
	if m.RuntimeVersion != "" {
		source, digest, failure := customMCPSource(customPath, command.SourceID)
		if m.RuntimeVersion == customruntime.LegacyVersion && failure == wire.MCPSourceInvalid {
			failure = wire.MCPSourceUnavailable
		}
		return mcpInvocation{source: source, digest: digest, policy: policy, customPath: customPath}, failure
	}
	source, digest, failure := projectedMCPSource(mcpProjection, mcpDescriptor, command.SourceID)
	if failure != "" {
		return mcpInvocation{}, failure
	}
	return mcpInvocation{source: source, digest: digest, policy: policy}, ""
}

func (inv mcpInvocation) current() bool {
	if inv.customPath != "" {
		_, digest, failure := customMCPSource(inv.customPath, inv.source.ID)
		return failure == "" && digest == inv.digest
	}
	return activeMCPDigest(mcpDescriptor) == inv.digest
}

func (h *Host) executeMCP(ctx context.Context, dir string, run *activeRun, callID string, command wire.RunCommand, invocation mcpInvocation) (string, string, string) {
	if invocation.policy == "ask" && !h.approveMCP(ctx, dir, run, callID, command) {
		return "", wire.Failed, wire.MCPApprovalDenied
	}
	if ctx.Err() != nil || !invocation.current() {
		return "", wire.Failed, wire.MCPSourceUnavailable
	}

	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client, err := openMCP(callCtx, invocation.source)
	if err != nil {
		return "", wire.Failed, wire.MCPConnectionFailed
	}
	defer client.close(callCtx)
	if err := client.findTool(callCtx, command.Name); err != nil {
		return "", wire.Failed, wire.MCPToolUnavailable
	}

	h.mu.Lock()
	if run.stopping || h.draining || callCtx.Err() != nil || !invocation.current() {
		h.mu.Unlock()
		return "", wire.Failed, wire.MCPSourceUnavailable
	}
	event := wire.Event{Type: "tool", ID: callID, ToolName: command.Name, Status: "running"}
	if err := h.appendEventLocked(dir, run, event); err != nil {
		h.mu.Unlock()
		return "", wire.Failed, wire.MCPEventUnavailable
	}
	// From this point a pre-prompt cancellation cannot prove that no external
	// action happened, even if the SDK has not seen its prompt yet.
	run.mcpDispatched = true
	h.mu.Unlock()

	text, failure := client.callTool(callCtx, command.Name, command.Arguments)
	// No terminal tool event is justified without a determinate remote outcome.
	if failure == wire.MCPResultUnknown {
		return "", wire.Unknown, failure
	}
	event.Status = "completed"
	if failure != "" {
		event.Status = "failed"
		event.Output, _ = json.Marshal(map[string]string{"failure": failure})
	} else {
		event.Output, _ = json.Marshal(map[string]string{"text": text})
	}
	if err := h.appendEvent(dir, run, event); err != nil {
		return "", wire.Unknown, wire.MCPResultUnknown
	}
	if failure != "" {
		return "", wire.Failed, failure
	}
	return text, "", ""
}
