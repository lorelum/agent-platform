package resident

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lorelum/agent-platform/internal/agents/codex"
	"github.com/lorelum/agent-platform/internal/agents/omp"
	"github.com/lorelum/agent-platform/internal/storage"
	"github.com/lorelum/agent-platform/internal/workerops"
)

type InstructionSelection struct {
	ConfigID     string `json:"configId"`
	Confirmation string `json:"confirmation"`
}
type InstructionRequest struct {
	Agent        string `json:"agent"`
	ConfigID     string `json:"configId,omitempty"`
	Clear        bool   `json:"clear"`
	Reload       bool   `json:"reload"`
	Confirmation string `json:"confirmation,omitempty"`
}
type InstructionPreview struct {
	InstructionRequest
	Snapshot *storage.Instruction `json:"snapshot,omitempty"`
	Path     string               `json:"path"`
	Revision int64                `json:"revision"`
	Layout   string               `json:"layout"`
	Warning  string               `json:"warning"`
}
type instructionInspection struct {
	Busy    bool                `json:"busy"`
	Layout  string              `json:"layout"`
	Warning string              `json:"warning"`
	Receipt *instructionReceipt `json:"receipt"`
}
type instructionReceipt struct {
	ID     string `json:"id"`
	Digest string `json:"digest"`
}
type instructionApply struct {
	Agent            string `json:"agent"`
	Content          string `json:"content"`
	Clear            bool   `json:"clear"`
	Reload           bool   `json:"reload"`
	Digest           string `json:"digest"`
	Layout           string `json:"layout"`
	InitializationID string `json:"initializationId,omitempty"`
}
type instructionResult struct {
	File     string              `json:"file"`
	Reason   string              `json:"reason"`
	Native   json.RawMessage     `json:"native"`
	Receipt  *instructionReceipt `json:"receipt"`
	Adoption string              `json:"adoption"`
}

func instructionHash(v any) string {
	raw, _ := json.Marshal(v)
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}
func instructionDigest(content string) string {
	h := sha256.Sum256([]byte(content))
	return hex.EncodeToString(h[:])
}
func instructionID(prefix string) (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("instruction identity: %w", err)
	}
	return prefix + hex.EncodeToString(b[:]), nil
}
func instructionPath(agent string) string {
	if agent == "codex" {
		return codex.UserInstructionsPath
	}
	return omp.UserInstructionsPath
}
func (c *Creator) InitialInstructionPreview(ctx context.Context, id string) (InstructionPreview, error) {
	v, err := c.store.GetInstruction(ctx, id)
	if err != nil {
		return InstructionPreview{}, err
	}
	return InstructionPreview{InstructionRequest: InstructionRequest{Agent: v.Agent, ConfigID: id, Confirmation: instructionHash(v)}, Snapshot: &v, Path: instructionPath(v.Agent)}, nil
}
func (c *Creator) prepareInitialInstructions(ctx context.Context, selections []InstructionSelection, agents []string) ([]storage.ContainerInstruction, error) {
	if len(selections) > 2 {
		return nil, storage.ErrInvalid
	}
	out := []storage.ContainerInstruction{}
	seen := map[string]bool{}
	for _, selection := range selections {
		p, err := c.InitialInstructionPreview(ctx, selection.ConfigID)
		if err != nil {
			return nil, err
		}
		if !containsAgent(agents, p.Agent) || seen[p.Agent] {
			return nil, fmt.Errorf("instruction agent must be installed and unique: %w", storage.ErrInvalid)
		}
		if p.Confirmation != selection.Confirmation {
			return nil, fmt.Errorf("initial instruction changed; confirm again: %w", storage.ErrConflict)
		}
		seen[p.Agent] = true
		id, err := instructionID("init-")
		if err != nil {
			return nil, err
		}
		out = append(out, storage.ContainerInstruction{Agent: p.Agent, Initial: true, Snapshot: p.Snapshot, Operation: storage.InstructionOperation{ID: id, Agent: p.Agent, Digest: instructionDigest(p.Snapshot.Content), Status: "accepted", File: "unknown", Adoption: "unknown"}})
	}
	return out, nil
}
func (c *Creator) inspectInstructions(ctx context.Context, id, agent string) (instructionInspection, error) {
	var out instructionInspection
	if c.skills == nil {
		return out, fmt.Errorf("worker operations unavailable: %w", storage.ErrConflict)
	}
	raw, err := c.skills.Call(ctx, id, "instructions/inspect", map[string]string{"agent": agent})
	if err != nil {
		return out, err
	}
	if err = json.Unmarshal(raw, &out); err != nil {
		return out, err
	}
	if len(out.Layout) != 64 {
		return out, fmt.Errorf("invalid native instruction inspection: %w", storage.ErrConflict)
	}
	return out, nil
}
func (c *Creator) InstructionPreview(ctx context.Context, id string, req InstructionRequest) (InstructionPreview, error) {
	p := InstructionPreview{InstructionRequest: req}
	p.Confirmation = ""
	if req.Agent != "codex" && req.Agent != "omp" {
		return p, storage.ErrInvalid
	}
	if req.Clear == (req.ConfigID != "") {
		return p, fmt.Errorf("select configuration or explicit clear: %w", storage.ErrInvalid)
	}
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return p, err
	}
	if container.Status != "running" {
		return p, ErrInvalidState
	}
	var refs storage.K8sRefs
	if json.Unmarshal([]byte(container.K8sRefsJSON), &refs) != nil || refs.Combination == nil || refs.Combination.Agents[req.Agent].Repository == "" {
		return p, fmt.Errorf("instruction agent is not installed: %w", storage.ErrConflict)
	}
	if !req.Clear {
		v, e := c.store.GetInstruction(ctx, req.ConfigID)
		if e != nil {
			return p, e
		}
		if v.Agent != req.Agent {
			return p, storage.ErrInvalid
		}
		p.Snapshot = &v
	}
	state, err := c.store.GetContainerInstruction(ctx, id, req.Agent)
	if err != nil {
		return p, err
	}
	inspectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	inspection, err := c.inspectInstructions(inspectCtx, id, req.Agent)
	if err != nil {
		return p, fmt.Errorf("native instruction layout unavailable; update runtime explicitly: %w", storage.ErrConflict)
	}
	if inspection.Busy {
		return p, fmt.Errorf("native instruction writer busy: %w", storage.ErrConflict)
	}
	p.Path = instructionPath(req.Agent)
	p.Revision = state.Revision
	p.Layout = inspection.Layout
	p.Warning = inspection.Warning
	p.Confirmation = instructionHash(struct {
		ID      string
		Runtime int64
		Preview InstructionPreview
	}{id, container.DesiredRevision, p})
	return p, nil
}
func (c *Creator) ApplyInstruction(ctx context.Context, id string, req InstructionRequest) (storage.InstructionOperation, error) {
	lock := c.ops.acquire(id)
	if !lock.mu.TryLock() {
		c.ops.release(id, lock)
		return storage.InstructionOperation{}, storage.ErrConflict
	}
	unlock := c.ops.unlockFunc(id, lock)
	handoff := false
	defer func() {
		if !handoff {
			unlock()
		}
	}()
	p, err := c.InstructionPreview(ctx, id, req)
	if err != nil {
		return storage.InstructionOperation{}, err
	}
	if req.Confirmation != p.Confirmation {
		return storage.InstructionOperation{}, fmt.Errorf("instruction content or target changed; confirm again: %w", storage.ErrConflict)
	}
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return storage.InstructionOperation{}, err
	}
	opID, err := instructionID("instructions-")
	if err != nil {
		return storage.InstructionOperation{}, err
	}
	content := ""
	if p.Snapshot != nil {
		content = p.Snapshot.Content
	}
	op := storage.InstructionOperation{ID: opID, Agent: req.Agent, Digest: instructionDigest(content), Clear: req.Clear, Reload: req.Reload, Status: "accepted", File: "unknown", Adoption: "unknown"}
	state := storage.ContainerInstruction{Agent: req.Agent, Revision: p.Revision, Snapshot: p.Snapshot, Operation: op}
	// DesiredRevision is included in the confirmation; a second preview above observes the lock-protected worker.
	if err = c.store.AcceptInstruction(ctx, id, state, container.DesiredRevision); err != nil {
		return op, err
	}
	state.Revision++
	handoff = true
	go func() { defer unlock(); c.executeInstruction(id, state, p.Layout) }()
	return op, nil
}
func (c *Creator) saveInstruction(id string, state *storage.ContainerInstruction) bool {
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if err := c.store.SetContainerInstruction(ctx, id, *state); err != nil {
		c.logger.Error("instruction accounting failed", "container", id, "err", err)
		return false
	}
	state.Revision++
	return true
}
func (c *Creator) executeInstruction(id string, state storage.ContainerInstruction, layout string) {
	state.Operation.Status = "dispatched"
	if !c.saveInstruction(id, &state) {
		return
	}
	req := instructionApply{Agent: state.Agent, Clear: state.Operation.Clear, Reload: state.Operation.Reload, Digest: state.Operation.Digest, Layout: layout}
	if state.Snapshot != nil {
		req.Content = state.Snapshot.Content
	}
	if state.Initial {
		req.InitializationID = state.Operation.ID
	}
	ctx, cancel := context.WithTimeout(context.Background(), 260*time.Second)
	raw, err := c.skills.Call(ctx, id, "instructions/apply", req)
	cancel()
	state.Operation.Status = "unknown"
	state.Operation.Reason = "transport-or-result-unconfirmed"
	var result instructionResult
	if err == nil && json.Unmarshal(raw, &result) == nil && (result.File == "succeeded" || result.File == "failed" || result.File == "unknown") {
		state.Operation.File = result.File
		state.Operation.Reason = result.Reason
		state.Operation.Native = result.Native
		state.Operation.Status = result.File
		if result.File == "succeeded" {
			state.Operation.Status = "completed"
		}
		if state.Initial && result.File == "succeeded" && (result.Receipt == nil || result.Receipt.ID != state.Operation.ID || result.Receipt.Digest != state.Operation.Digest) {
			state.Operation.Status = "unknown"
			state.Operation.Reason = "initialization-receipt-unconfirmed"
		}
	}
	// File IO and Reload cannot prove prompt adoption; no health/catalog inference.
	if state.Operation.Status == "completed" {
		state.Snapshot = nil
	}
	c.saveInstruction(id, &state)
}

// Called under the existing worker lock. Recovery never replays dispatched writes.
func (c *Creator) checkInitialInstructions(ctx context.Context, id string) {
	if c.skills == nil {
		return
	}
	for _, agent := range []string{"codex", "omp"} {
		state, err := c.store.GetContainerInstruction(ctx, id, agent)
		if err != nil || state.Revision == 0 {
			continue
		}
		status := state.Operation.Status
		if status == "completed" || status == "failed" {
			continue
		}
		if !state.Initial {
			if status == "accepted" || status == "dispatched" {
				state.Operation.Status = "unknown"
				state.Operation.Reason = "control-plane-result-unconfirmed"
				c.saveInstruction(id, &state)
			}
			continue
		}
		inspectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		inspection, err := c.inspectInstructions(inspectCtx, id, agent)
		cancel()
		if err != nil {
			var rpcError *workerops.RPCError
			if errors.As(err, &rpcError) {
				state.Operation.Status = "unknown"
				if status == "accepted" {
					state.Operation.Status = "failed"
				}
				state.Operation.Reason = "initialization-inspection-failed"
				c.saveInstruction(id, &state)
			}
			continue
		}
		if status != "accepted" {
			if inspection.Receipt != nil && inspection.Receipt.ID == state.Operation.ID && inspection.Receipt.Digest == state.Operation.Digest {
				state.Operation.Status = "completed"
				state.Operation.File = "succeeded"
				state.Operation.Reason = ""
				state.Snapshot = nil
			} else {
				if status == "unknown" {
					continue
				}
				state.Operation.Status = "unknown"
				state.Operation.Reason = "initialization-receipt-unconfirmed"
			}
			c.saveInstruction(id, &state)
			continue
		}
		if !inspection.Busy {
			c.executeInstruction(id, state, inspection.Layout)
		}
	}
}
