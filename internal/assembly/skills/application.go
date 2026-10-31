package skills

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"time"

	"github.com/lorelum/agent-platform/internal/apperr"
)

type Application struct {
	store  ApplicationRepository
	skills SkillsRuntime
	facts  EnvironmentFacts
	locks  OperationLocks
	logger *slog.Logger
}

func NewApplication(repo ApplicationRepository, runtime SkillsRuntime, facts EnvironmentFacts, locks OperationLocks, logger *slog.Logger) *Application {
	if logger == nil {
		logger = slog.Default()
	}
	return &Application{store: repo, skills: runtime, facts: facts, locks: locks, logger: logger}
}

type SkillsRuntime interface {
	Call(context.Context, string, string, any) (json.RawMessage, error)
}

type SkillsPreview struct {
	Snapshot        SkillSnapshot `json:"snapshot"`
	Revision        int64         `json:"revision"`
	Replace         []string      `json:"replace"`
	Remove          []string      `json:"remove"`
	Reload          bool          `json:"reload"`
	Confirmation    string        `json:"confirmation"`
	runtimeRevision int64
}

func initialConfirmation(snapshot SkillSnapshot) string {
	raw, _ := json.Marshal(snapshot)
	return Hash(raw)
}
func (c *Application) PrepareInitialSkills(ctx context.Context, template, confirmation string) (*SkillInitialization, error) {
	if template == "" {
		if confirmation != "" {
			return nil, apperr.ErrInvalid
		}
		return nil, nil
	}
	snapshot, err := New(c.store).Resolve(ctx, template)
	if err != nil {
		return nil, err
	}
	if confirmation != initialConfirmation(snapshot) {
		return nil, fmt.Errorf("initial skills changed; confirm again: %w", apperr.ErrConflict)
	}
	id, err := NewID("init-")
	if err != nil {
		return nil, err
	}
	req := SkillsRequest{Package: snapshot.Package, Digest: snapshot.Digest, Remove: []string{}, InitializationID: id}
	if err = ValidateSkillsFrame(req); err != nil {
		return nil, err
	}
	return &SkillInitialization{ID: id, Snapshot: snapshot, Package: snapshot.Package, Status: "accepted"}, nil
}
func (c *Application) InitialSkillsPreview(ctx context.Context, template string) (SkillsPreview, error) {
	snapshot, err := New(c.store).Resolve(ctx, template)
	if err != nil {
		return SkillsPreview{}, err
	}
	replace := []string{}
	for _, m := range snapshot.Members {
		replace = append(replace, m.Directory)
	}
	if err = ValidateSkillsFrame(SkillsRequest{Package: snapshot.Package, Digest: snapshot.Digest, Remove: []string{}, InitializationID: "init-000000000000000000000000"}); err != nil {
		return SkillsPreview{}, err
	}
	return SkillsPreview{Snapshot: snapshot, Replace: replace, Remove: []string{}, Confirmation: initialConfirmation(snapshot)}, nil
}
func (c *Application) SkillsPreview(ctx context.Context, id, template string, reload bool) (SkillsPreview, error) {
	container, err := c.facts.GetContentFacts(ctx, id)
	if err != nil {
		return SkillsPreview{}, err
	}
	if !container.Running {
		return SkillsPreview{}, fmt.Errorf("skills require running worker: %w", c.facts.InvalidState())
	}
	if !container.Valid || !container.SharedContent || container.ContentPending {
		return SkillsPreview{}, fmt.Errorf("explicit whole-group update with shared content volume required: %w", apperr.ErrConflict)
	}
	snapshot, err := New(c.store).Resolve(ctx, template)
	if err != nil {
		return SkillsPreview{}, err
	}
	state, err := c.store.GetContainerSkills(ctx, id)
	if err != nil {
		return SkillsPreview{}, err
	}
	preview := SkillsPreview{Snapshot: snapshot, Revision: state.Revision, Replace: []string{}, Remove: []string{}, Reload: reload, runtimeRevision: container.DesiredRevision}
	for _, m := range snapshot.Members {
		preview.Replace = append(preview.Replace, m.Directory)
	}
	for _, directory := range state.Directories {
		if !slices.Contains(preview.Replace, directory) {
			preview.Remove = append(preview.Remove, directory)
		}
	}
	sort.Strings(preview.Remove)
	if err = ValidateSkillsFrame(SkillsRequest{Package: snapshot.Package, Digest: snapshot.Digest, Remove: preview.Remove, Reload: reload}); err != nil {
		return SkillsPreview{}, err
	}
	raw, _ := json.Marshal(struct {
		ID              string
		Revision        int64
		Snapshot        SkillSnapshot
		Replace, Remove []string
		Reload          bool
		RuntimeRevision int64
	}{id, state.Revision, snapshot, preview.Replace, preview.Remove, reload, container.DesiredRevision})
	preview.Confirmation = Hash(raw)
	return preview, nil
}
func (c *Application) InjectSkills(ctx context.Context, id, template, confirmation string, reload bool) (SkillOperation, error) {
	unlock, err := c.locks.WaitLock(ctx, id)
	if err != nil {
		return SkillOperation{}, err
	}
	handedOff := false
	defer func() {
		if !handedOff {
			unlock()
		}
	}()
	preview, err := c.SkillsPreview(ctx, id, template, reload)
	if err != nil {
		return SkillOperation{}, err
	}
	if confirmation != preview.Confirmation {
		return SkillOperation{}, fmt.Errorf("skills content or scope changed; confirm again: %w", apperr.ErrConfirmationExpired)
	}
	if c.skills == nil {
		return SkillOperation{}, fmt.Errorf("skills runtime unavailable: %w", apperr.ErrConflict)
	}
	inspectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	inspection, err := c.inspectSkills(inspectCtx, id)
	cancel()
	if err != nil {
		return SkillOperation{}, fmt.Errorf("skills layout/capability inspection failed; update whole group explicitly: %w", apperr.ErrConflict)
	}
	if inspection.Busy {
		return SkillOperation{}, fmt.Errorf("worker skills still busy: %w", apperr.ErrOperationBusy)
	}
	state, err := c.store.GetContainerSkills(ctx, id)
	if err != nil {
		return SkillOperation{}, err
	}
	operationID, err := NewID("skills-")
	if err != nil {
		return SkillOperation{}, err
	}
	operation := SkillOperation{ID: operationID, Digest: preview.Snapshot.Digest, Status: "accepted", Reload: reload, Items: []SkillOutcome{}}
	for _, directory := range preview.Replace {
		if !slices.Contains(state.Directories, directory) {
			state.Directories = append(state.Directories, directory)
		}
		operation.Items = append(operation.Items, SkillOutcome{Directory: directory, Action: "replace", Status: "unknown"})
	}
	for _, directory := range preview.Remove {
		operation.Items = append(operation.Items, SkillOutcome{Directory: directory, Action: "remove", Status: "unknown"})
	}
	if state.Initial != nil && state.Initial.Status != "completed" {
		state.Initial.Status = "superseded"
		state.Initial.Package = ""
	}
	state.Operation = &operation
	if err := ctx.Err(); err != nil {
		return SkillOperation{}, err
	}
	if err = c.store.AcceptContainerSkills(ctx, id, preview.Revision, preview.runtimeRevision, preview.Snapshot, state); err != nil {
		if errors.Is(err, apperr.ErrConflict) && !errors.Is(err, apperr.ErrOperationBusy) {
			return SkillOperation{}, fmt.Errorf("skills acceptance changed: %w", apperr.ErrConfirmationExpired)
		}
		return SkillOperation{}, err
	}
	state.Revision = preview.Revision + 1
	accepted := operation
	accepted.Items = slices.Clone(operation.Items)
	handedOff = true
	go func() {
		defer unlock()
		c.executeSkills(id, state, SkillsRequest{Package: preview.Snapshot.Package, Digest: preview.Snapshot.Digest, Remove: preview.Remove, Reload: reload})
	}()
	return accepted, nil
}
func (c *Application) saveSkills(id string, state ContainerSkills) bool {
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if err := c.store.SetContainerSkills(ctx, id, state, state.Revision); err != nil {
		c.logger.Error("skills state write failed", "container", id, "err", err)
		return false
	}
	return true
}
func (c *Application) executeSkills(id string, state ContainerSkills, req SkillsRequest) {
	state.Operation.Status = "dispatched"
	if req.InitializationID != "" {
		state.Initial.Status = "dispatched"
	}
	if !c.saveSkills(id, state) {
		return
	}
	state.Revision++
	ctx, cancel := context.WithTimeout(context.Background(), 260*time.Second)
	result, err := c.applySkills(ctx, id, req)
	cancel()
	state.Operation.Status = "unknown"
	state.Operation.Reason = "transport-or-result-unconfirmed"
	if req.InitializationID != "" {
		state.Initial.Status = "unknown"
	}
	if err == nil {
		expected := map[string]string{}
		for _, item := range state.Operation.Items {
			expected[item.Directory] = item.Action
		}
		seen := map[string]bool{}
		valid := len(result.Items) == len(expected)
		for _, item := range result.Items {
			if expected[item.Directory] != item.Action || seen[item.Directory] || (item.Status != "succeeded" && item.Status != "failed" && item.Status != "unknown") {
				valid = false
			}
			seen[item.Directory] = true
		}
		if valid {
			state.Operation.Items = result.Items
			state.Operation.Native = result.Native
			state.Operation.Status = "completed"
			state.Operation.Reason = ""
			for _, item := range result.Items {
				if item.Status != "succeeded" {
					state.Operation.Status = "partial"
				}
				if item.Action == "remove" && item.Status == "succeeded" {
					state.Directories = slices.DeleteFunc(state.Directories, func(name string) bool { return name == item.Directory })
				}
			}
			if req.InitializationID != "" {
				state.Initial.Status = "failed"
				if state.Operation.Status == "completed" && result.Receipt != nil && result.Receipt.ID == req.InitializationID && result.Receipt.Digest == req.Digest {
					state.Initial.Status = "completed"
					state.Initial.Package = ""
				} else if state.Operation.Status == "completed" {
					state.Initial.Status = "unknown"
					state.Operation.Status = "unknown"
					state.Operation.Reason = "initialization-receipt-unconfirmed"
				}
			}
		}
	}
	c.saveSkills(id, state)
}

// Called with the existing container lock. Orphaned manual requests become
// unknown; only initial requests can recover accounting from a durable receipt.
func (c *Application) CheckInitialSkills(ctx context.Context, id string) {
	state, err := c.store.GetContainerSkills(ctx, id)
	if err != nil || c.skills == nil {
		return
	}
	if state.Operation != nil && (state.Initial == nil || state.Operation.ID != state.Initial.ID) &&
		(state.Operation.Status == "accepted" || state.Operation.Status == "dispatched") {
		state.Operation.Status = "unknown"
		state.Operation.Reason = "control-plane-result-unconfirmed"
		if !c.saveSkills(id, state) {
			return
		}
		state.Revision++
	}
	if state.Initial == nil || state.Initial.Status == "completed" || state.Initial.Status == "failed" || state.Initial.Status == "superseded" {
		return
	}
	container, err := c.facts.GetContentFacts(ctx, id)
	if err != nil || !container.Running {
		return
	}
	if !container.Valid || container.ContentPending {
		return
	}
	inspectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	inspection, err := c.inspectSkills(inspectCtx, id)
	cancel()
	if err != nil {
		var rpcError *apperr.RPCError
		if errors.As(err, &rpcError) {
			if state.Initial.Status == "accepted" {
				state.Initial.Status = "failed"
			} else {
				state.Initial.Status = "unknown"
			}
			if state.Operation != nil && state.Operation.ID == state.Initial.ID {
				state.Operation.Status = "unknown"
				state.Operation.Reason = "initialization-inspection-failed"
			}
			c.saveSkills(id, state)
		}
		return
	}
	initial := state.Initial
	if initial.Status != "accepted" {
		if inspection.Receipt != nil && inspection.Receipt.ID == initial.ID && inspection.Receipt.Digest == initial.Snapshot.Digest {
			initial.Status = "completed"
			initial.Package = ""
			if state.Operation != nil && state.Operation.ID == initial.ID {
				state.Operation.Status = "completed"
				state.Operation.Reason = ""
				for i := range state.Operation.Items {
					state.Operation.Items[i].Status = "succeeded"
				}
			}
		} else {
			if initial.Status == "unknown" && (state.Operation == nil || state.Operation.ID != initial.ID || (state.Operation.Status != "accepted" && state.Operation.Status != "dispatched")) {
				return
			}
			initial.Status = "unknown"
			if state.Operation != nil && state.Operation.ID == initial.ID {
				state.Operation.Status = "unknown"
				state.Operation.Reason = "initialization-receipt-unconfirmed"
			}
		}
		c.saveSkills(id, state)
		return
	}
	if inspection.Busy {
		return
	}
	if !container.SharedContent {
		initial.Status = "failed"
		c.saveSkills(id, state)
		return
	}
	state.Operation = &SkillOperation{ID: initial.ID, Digest: initial.Snapshot.Digest, Status: "accepted", Items: []SkillOutcome{}}
	for _, member := range initial.Snapshot.Members {
		if !slices.Contains(state.Directories, member.Directory) {
			state.Directories = append(state.Directories, member.Directory)
		}
		state.Operation.Items = append(state.Operation.Items, SkillOutcome{Directory: member.Directory, Action: "replace", Status: "unknown"})
	}
	if !c.saveSkills(id, state) {
		return
	}
	state.Revision++
	c.executeSkills(id, state, SkillsRequest{Package: initial.Package, Digest: initial.Snapshot.Digest, Remove: []string{}, InitializationID: initial.ID})
}
