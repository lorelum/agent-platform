package instructions

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/native/codex"
	"github.com/lorelum/agent-platform/internal/controlplane/native/omp"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/workercontract/residentagents"
)

type Application struct {
	store  ApplicationRepository
	skills Runtime
	facts  EnvironmentFacts
	locks  OperationLocks
	logger *slog.Logger
}

func NewApplication(repo ApplicationRepository, runtime Runtime, facts EnvironmentFacts, locks OperationLocks, logger *slog.Logger) *Application {
	if logger == nil {
		logger = slog.Default()
	}
	return &Application{store: repo, skills: runtime, facts: facts, locks: locks, logger: logger}
}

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
	Snapshot        *Instruction `json:"snapshot,omitempty"`
	Path            string       `json:"path"`
	Revision        int64        `json:"revision"`
	Layout          string       `json:"layout"`
	Warning         string       `json:"warning"`
	runtimeRevision int64
	previousName    string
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
	File         string              `json:"file"`
	Reason       string              `json:"reason"`
	ReloadStatus string              `json:"reloadStatus,omitempty"`
	Receipt      *instructionReceipt `json:"receipt"`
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
func (c *Application) InitialInstructionPreview(ctx context.Context, id string) (InstructionPreview, error) {
	v, err := c.store.GetInstruction(ctx, id)
	if err != nil {
		return InstructionPreview{}, err
	}
	return InstructionPreview{InstructionRequest: InstructionRequest{Agent: v.Agent, ConfigID: id, Confirmation: instructionHash(v)}, Snapshot: &v, Path: instructionPath(v.Agent)}, nil
}
func (c *Application) PrepareInitialInstructions(ctx context.Context, selections []InstructionSelection, agents []string) ([]ContainerInstruction, error) {
	if len(selections) > len(residentagents.Default().InstructionIDs()) {
		return nil, apperr.ErrInvalid
	}
	out := []ContainerInstruction{}
	seen := map[string]bool{}
	for _, selection := range selections {
		p, err := c.InitialInstructionPreview(ctx, selection.ConfigID)
		if err != nil {
			return nil, err
		}
		if !residentagents.Default().SupportsInstructions(p.Agent) || !slices.Contains(agents, p.Agent) || seen[p.Agent] {
			return nil, fmt.Errorf("instruction agent must be installed and unique: %w", apperr.ErrInvalid)
		}
		if p.Confirmation != selection.Confirmation {
			return nil, fmt.Errorf("initial instruction changed; confirm again: %w", apperr.ErrConflict)
		}
		seen[p.Agent] = true
		id, err := instructionID("init-")
		if err != nil {
			return nil, err
		}
		out = append(out, ContainerInstruction{Agent: p.Agent, Name: p.Snapshot.Name, Initial: true, Snapshot: p.Snapshot, Operation: InstructionOperation{ID: id, Agent: p.Agent, Digest: instructionDigest(p.Snapshot.Content), Status: "accepted", File: "unknown"}})
		if strings.HasPrefix(p.Snapshot.ID, "public-") {
			out[len(out)-1].PublicVersionID = p.Snapshot.ID
		}
	}
	return out, nil
}
func (c *Application) inspectInstructions(ctx context.Context, id, agent string) (instructionInspection, error) {
	var out instructionInspection
	if c.skills == nil {
		return out, fmt.Errorf("worker operations unavailable: %w", apperr.ErrConflict)
	}
	raw, err := c.skills.Call(ctx, id, "instructions/inspect", map[string]string{"agent": agent})
	if err != nil {
		return out, err
	}
	if err = json.Unmarshal(raw, &out); err != nil {
		return out, err
	}
	if len(out.Layout) != 64 {
		return out, fmt.Errorf("invalid native instruction inspection: %w", apperr.ErrConflict)
	}
	return out, nil
}
func (c *Application) InstructionPreview(ctx context.Context, id string, req InstructionRequest) (InstructionPreview, error) {
	p := InstructionPreview{InstructionRequest: req}
	p.Confirmation = ""
	if !residentagents.Default().SupportsInstructions(req.Agent) {
		return p, apperr.ErrInvalid
	}
	if req.Clear == (req.ConfigID != "") {
		return p, fmt.Errorf("select configuration or explicit clear: %w", apperr.ErrInvalid)
	}
	container, err := c.facts.GetInstructionFacts(ctx, id)
	if err != nil {
		return p, err
	}
	if !container.Running {
		return p, c.facts.InvalidState()
	}
	if !container.Valid || !container.Agents[req.Agent] {
		return p, fmt.Errorf("instruction agent is not installed: %w", apperr.ErrConflict)
	}
	if !req.Clear {
		v, e := c.store.GetInstruction(ctx, req.ConfigID)
		if e != nil {
			return p, e
		}
		if v.Agent != req.Agent {
			return p, apperr.ErrInvalid
		}
		p.Snapshot = &v
	}
	state, err := c.store.GetContainerInstruction(ctx, id, req.Agent)
	if err != nil {
		return p, err
	}
	p.previousName = state.Name
	if p.previousName == "" && state.Snapshot != nil {
		p.previousName = state.Snapshot.Name
	}
	inspectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	inspection, err := c.inspectInstructions(inspectCtx, id, req.Agent)
	if err != nil {
		return p, fmt.Errorf("native instruction layout unavailable; update runtime explicitly: %w", apperr.ErrConflict)
	}
	if inspection.Busy {
		return p, fmt.Errorf("native instruction writer busy: %w", apperr.ErrOperationBusy)
	}
	p.Path = instructionPath(req.Agent)
	p.Revision = state.Revision
	p.runtimeRevision = container.DesiredRevision
	p.Layout = inspection.Layout
	p.Warning = inspection.Warning
	p.Confirmation = instructionHash(struct {
		ID      string
		Runtime int64
		Preview InstructionPreview
	}{id, p.runtimeRevision, p})
	return p, nil
}
func (c *Application) ApplyInstruction(ctx context.Context, id string, req InstructionRequest) (InstructionOperation, error) {
	unlock, err := c.locks.WaitLock(ctx, id)
	if err != nil {
		return InstructionOperation{}, err
	}
	handoff := false
	defer func() {
		if !handoff {
			unlock()
		}
	}()
	p, err := c.InstructionPreview(ctx, id, req)
	if err != nil {
		return InstructionOperation{}, err
	}
	if req.Confirmation != p.Confirmation {
		return InstructionOperation{}, fmt.Errorf("instruction content or target changed; confirm again: %w", apperr.ErrConfirmationExpired)
	}
	opID, err := instructionID("instructions-")
	if err != nil {
		return InstructionOperation{}, err
	}
	content, name := "", p.previousName
	if p.Snapshot != nil {
		content, name = p.Snapshot.Content, p.Snapshot.Name
	}
	op := InstructionOperation{ID: opID, Agent: req.Agent, Digest: instructionDigest(content), Clear: req.Clear, Reload: req.Reload, Status: "accepted", File: "unknown"}
	state := ContainerInstruction{Agent: req.Agent, Name: name, Revision: p.Revision, Snapshot: p.Snapshot, Operation: op}
	if p.Snapshot != nil && strings.HasPrefix(p.Snapshot.ID, "public-") {
		state.PublicVersionID = p.Snapshot.ID
	}
	if err := ctx.Err(); err != nil {
		return InstructionOperation{}, err
	}
	if err = c.store.AcceptInstruction(ctx, id, state, p.runtimeRevision); err != nil {
		if errors.Is(err, apperr.ErrConflict) && !errors.Is(err, apperr.ErrOperationBusy) {
			return op, fmt.Errorf("instruction acceptance changed: %w", apperr.ErrConfirmationExpired)
		}
		return op, err
	}
	state.Revision++
	handoff = true
	go func() { defer unlock(); c.executeInstruction(id, state, p.Layout) }()
	return op, nil
}
func (c *Application) saveInstruction(id string, state *ContainerInstruction) bool {
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if err := c.store.SetContainerInstruction(ctx, id, *state); err != nil {
		c.logger.Error("instruction accounting failed", "container", id, "err", err)
		return false
	}
	state.Revision++
	return true
}
func (c *Application) executeInstruction(id string, state ContainerInstruction, layout string) {
	if state.Name == "" && state.Snapshot != nil {
		state.Name = state.Snapshot.Name
	}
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
		state.Operation.ReloadStatus = result.ReloadStatus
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
		if state.Operation.Clear {
			state.Name = ""
		}
		state.Snapshot = nil
	}
	c.saveInstruction(id, &state)
}

// Called under the existing worker lock. Recovery never replays dispatched writes.
func (c *Application) CheckInitialInstructions(ctx context.Context, id string) {
	if c.skills == nil {
		return
	}
	for _, agent := range residentagents.Default().IDs() {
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
			var rpcError *apperr.RPCError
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
				if state.Snapshot != nil {
					state.Name = state.Snapshot.Name
				}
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
