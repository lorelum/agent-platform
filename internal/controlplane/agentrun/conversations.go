package agentrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
)

// FailureClaimUnconfirmed is CP's timed-out, unfenced missing-claim observation.
const FailureClaimUnconfirmed = "worker_claim_unconfirmed"

// FailureObservationUnavailable is CP's timed-out observation without Worker evidence.
const FailureObservationUnavailable = "worker_observation_unavailable"

// Scope is derived by CP from the currently authorized Worker generation.
type Scope struct {
	Owner, WorkerID, PodUID string
	RunCapabilities         RunCapabilities
	RequiredCustomTool      string
	RequiredSkill           string
	RequiredMCPSource       string
	RequiredMCPTool         string
	DefinitionFilter        string
	OmitCommands            bool
	EventDelta              bool
	AuthGuard               *ConversationAuthGuard
}

// ConversationAuthGuard pins the authorized account, password Secret generation,
// and Worker generation across long-poll waits.
type ConversationAuthGuard struct {
	PaseoRevision   uint64
	DesiredRevision int64
	K8sRefsJSON     string
	PasswordUID     string
}

var (
	ErrHistoryAccountRevoked = errors.New("conversation history account revoked")
	ErrHistoryTargetChanged  = errors.New("conversation history target changed")
)

type RunCapabilities struct {
	SaveResult           bool
	CommandsV2           bool
	ThinkingLevel        bool
	PolicyOverrides      bool
	SkillDirs            bool
	CustomRuntimeVersion string
	CustomMCPConfigured  bool
}

type DefinitionSummary struct {
	DefinitionID                           string            `json:"definitionId"`
	Model                                  string            `json:"model"`
	ThinkingLevel                          string            `json:"thinkingLevel,omitempty"`
	Commands                               []Command         `json:"commands,omitempty"`
	NeedsSaveResult, NeedsSkills, NeedsMCP bool              `json:"-"`
	RuntimeVersion                         string            `json:"-"`
	ManagedMCP                             []wire.MCPToolRef `json:"-"`
}

type Command struct {
	Name         string `json:"name"`
	Kind         string `json:"kind"`
	Description  string `json:"description,omitempty"`
	ArgumentHint string `json:"argumentHint,omitempty"`
}

type Conversation struct {
	ConversationID string `json:"conversationId"`
	DefinitionID   string `json:"definitionId"`
	WorkspaceID    string `json:"workspaceId,omitempty"`
}

type ConversationInput struct {
	DefinitionID string `json:"definitionId,omitempty"`
	WorkspaceID  string `json:"workspaceId,omitempty"`
	MessageID    string `json:"messageId"`
	Input        string `json:"input"`
}

type RunSummary struct {
	RunID    string `json:"runId"`
	Status   string `json:"status"`
	Revision int64  `json:"revision,omitempty"`
}

type EventPage struct {
	Cursor int64             `json:"cursor"`
	Events []json.RawMessage `json:"events"`
}

type Snapshot struct {
	ConversationID string       `json:"conversationId"`
	DefinitionID   string       `json:"definitionId"`
	ActiveRunID    string       `json:"activeRunId,omitempty"`
	Runs           []RunSummary `json:"runs"`
	SnapshotCursor int64        `json:"snapshotCursor"`
	EventPage
}

const maxParkedEventWaiters = 128

type eventWaiterKey struct {
	workerID string
	cid      string
}

type eventWaiter struct {
	ch   chan struct{}
	refs int
}

type conversationEventHub struct {
	mu      sync.Mutex
	waiters map[eventWaiterKey]*eventWaiter
	parked  int
}

func (h *conversationEventHub) acquire(workerID, cid string) (*eventWaiter, <-chan struct{}) {
	key := eventWaiterKey{workerID: workerID, cid: cid}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.waiters == nil {
		h.waiters = make(map[eventWaiterKey]*eventWaiter)
	}
	w := h.waiters[key]
	if w == nil {
		w = &eventWaiter{ch: make(chan struct{})}
		h.waiters[key] = w
	}
	w.refs++
	return w, w.ch
}

func (h *conversationEventHub) release(workerID, cid string, w *eventWaiter) {
	key := eventWaiterKey{workerID: workerID, cid: cid}
	h.mu.Lock()
	defer h.mu.Unlock()
	w.refs--
	if w.refs == 0 && h.waiters[key] == w {
		delete(h.waiters, key)
	}
}

func (h *conversationEventHub) tryPark() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.parked >= maxParkedEventWaiters {
		return false
	}
	h.parked++
	return true
}

func (h *conversationEventHub) unpark() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.parked--
}

func (h *conversationEventHub) notifyConversation(cid string) {
	if cid == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for key, w := range h.waiters {
		if key.cid == cid {
			close(w.ch)
			delete(h.waiters, key)
		}
	}
}

func (h *conversationEventHub) notifyWorker(workerID string) {
	if workerID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for key, w := range h.waiters {
		if key.workerID == workerID {
			close(w.ch)
			delete(h.waiters, key)
		}
	}
}

type conversationChanges struct {
	mu   sync.Mutex
	next chan struct{}
}

func (s *Service) ConversationChanges() <-chan struct{} {
	s.changes.mu.Lock()
	defer s.changes.mu.Unlock()
	return s.changes.next
}

func (s *Service) notifyConversation() {
	s.changes.mu.Lock()
	defer s.changes.mu.Unlock()
	close(s.changes.next)
	s.changes.next = make(chan struct{})
}

func (s *Service) notifyConversationEvents(cid string) {
	s.eventHub.notifyConversation(cid)
}

// NotifyWorkerEvents wakes only parked conversation event waiters belonging to workerID.
func (s *Service) NotifyWorkerEvents(workerID string) {
	s.eventHub.notifyWorker(workerID)
}

func (s *Service) wakeDispatcher() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) Enabled() bool { return s.workers != nil }

// ConversationAvailable probes the actual Pod via the distinct Run role.
func (s *Service) ConversationAvailable(ctx context.Context, scope Scope) error {
	_, err := s.ConversationCapabilities(ctx, scope)
	return err
}

func (s *Service) ConversationCapabilities(ctx context.Context, scope Scope) (RunCapabilities, error) {
	prober, ok := s.workers.(interface {
		ConversationCapabilities(context.Context, Scope) (RunCapabilities, error)
	})
	if !ok {
		return RunCapabilities{}, ErrUnavailable
	}
	return prober.ConversationCapabilities(ctx, scope)
}

func (s *Service) Definitions(ctx context.Context, scope Scope) ([]DefinitionSummary, error) {
	definitions, err := s.store.RunDefinitions(ctx, scope)
	if err != nil {
		return definitions, err
	}
	compatible := definitions[:0]
	capabilities := scope.RunCapabilities
	var selected map[wire.MCPToolRef]struct{}
	var needsLocalMCP bool
	for _, d := range definitions {
		if scope.DefinitionFilter != "" && scope.DefinitionFilter != d.DefinitionID {
			continue
		}
		if d.RuntimeVersion != "" && !customruntime.Compatible(d.RuntimeVersion, capabilities.CustomRuntimeVersion) ||
			d.NeedsSaveResult && !capabilities.SaveResult ||
			d.NeedsSkills && !capabilities.CommandsV2 ||
			d.NeedsMCP && !capabilities.CommandsV2 {
			continue
		}
		if scope.OmitCommands || !capabilities.CommandsV2 {
			d.Commands = nil
		} else if capabilities.CustomMCPConfigured {
			for _, ref := range d.ManagedMCP {
				if ref.Policy == "allow" {
					if selected == nil {
						selected = make(map[wire.MCPToolRef]struct{})
					}
					selected[ref] = struct{}{}
				}
				if ref.Policy == "ask" {
					needsLocalMCP = true
				}
			}
		}
		compatible = append(compatible, d)
	}
	var published []wire.MCPToolRef
	if len(selected) != 0 {
		if worker, ok := s.workers.(interface {
			DiscoverManagedMCP(context.Context, Scope, []wire.MCPToolRef) ([]wire.MCPToolRef, error)
		}); ok {
			refs := make([]wire.MCPToolRef, 0, len(selected))
			for ref := range selected {
				refs = append(refs, ref)
			}
			probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			result, err := worker.DiscoverManagedMCP(probeCtx, scope, refs)
			cancel()
			if err == nil {
				published = result
			}
		}
	}
	var configured []wire.MCPToolRef
	if needsLocalMCP {
		configured = s.availableManagedMCP(ctx, scope)
	}
	for i := range compatible {
		d := &compatible[i]
		if len(d.ManagedMCP) == 0 {
			continue
		}
		d.Commands = slices.DeleteFunc(d.Commands, func(command Command) bool {
			if !strings.HasPrefix(command.Name, "mcp:") {
				return false
			}
			return !slices.ContainsFunc(d.ManagedMCP, func(ref wire.MCPToolRef) bool {
				if command.Name != "mcp:"+ref.SourceID+":"+ref.ToolName {
					return false
				}
				var available []wire.MCPToolRef
				switch ref.Policy {
				case "ask":
					available = configured
				case "allow":
					available = published
				}
				return slices.ContainsFunc(available, func(tool wire.MCPToolRef) bool {
					return tool.SourceID == ref.SourceID && tool.ToolName == ref.ToolName
				})
			})
		})
	}
	return compatible, nil
}

func (s *Service) Conversations(ctx context.Context, scope Scope) ([]Conversation, error) {
	return s.store.RunConversations(ctx, scope)
}

func (s *Service) ConversationRevisions(ctx context.Context) (map[string]int64, error) {
	return s.store.ConversationRevisions(ctx)
}

func (s *Service) StartConversation(ctx context.Context, scope Scope, cid string, input ConversationInput) (Receipt, error) {
	if wire.ReservedRunCommand(input.Input) {
		cmd, err := wire.ParseRunCommand(input.Input)
		if strings.HasPrefix(input.Input, "/mcp") ||
			strings.HasPrefix(input.Input, "/tool") && (err != nil || cmd.Name != wire.ResultTool) {
			return Receipt{}, apperr.ErrInvalid
		}
		switch cmd.Kind {
		case "tool":
			scope.RequiredCustomTool = cmd.Name
		case "skill":
			scope.RequiredSkill = cmd.Name
		}
	}
	return s.startConversation(ctx, scope, cid, input, s.Enabled())
}

var (
	ErrRunCommandsUnavailable = errors.New(FailureRunCommandsUnavailable)
	ErrRunCommandNotSelected  = errors.New(wire.RunCommandNotSelected)
)

func (s *Service) StartCommandConversation(ctx context.Context, scope Scope, cid string, input ConversationInput) (Receipt, error) {
	cmd, err := wire.ParseRunCommand(input.Input)
	if err != nil || (cmd.Kind != "mcp" && (cmd.Kind != "tool" || cmd.Name == wire.ResultTool)) {
		return Receipt{}, apperr.ErrInvalid
	}
	supported := scope.RunCapabilities.CommandsV2
	if cmd.Kind == "tool" {
		scope.RequiredCustomTool = cmd.Name
		supported = supported && scope.RunCapabilities.CustomRuntimeVersion == customruntime.Version
	} else {
		scope.RequiredMCPSource, scope.RequiredMCPTool = cmd.SourceID, cmd.Name
	}
	// Disabled admission still resolves existing receipts, without inserting a turn.
	r, err := s.startConversation(ctx, scope, cid, input, s.Enabled() && supported)
	if !supported && errors.Is(err, ErrUnavailable) {
		return Receipt{}, ErrRunCommandsUnavailable
	}
	return r, err
}

func (s *Service) startConversation(ctx context.Context, scope Scope, cid string, input ConversationInput, enabled bool) (Receipt, error) {
	if cid != "" && !wire.ValidID(cid) {
		return Receipt{}, apperr.ErrNotFound
	}
	if !requestKey.MatchString(input.MessageID) || strings.TrimSpace(input.Input) == "" || len(input.Input) > MaxInput {
		return Receipt{}, apperr.ErrInvalid
	}
	if cid == "" && (!definitionID.MatchString(input.DefinitionID) || !requestKey.MatchString(input.WorkspaceID)) {
		return Receipt{}, apperr.ErrInvalid
	}
	r, fresh, err := s.store.AcceptConversationRun(ctx, scope, cid, input, enabled)
	if err == nil {
		if fresh {
			if cid == "" {
				s.notifyConversation()
			}
			s.notifyConversationEvents(r.ConversationID)
		}
		s.wakeDispatcher()
	}
	return r, err
}

func (s *Service) Snapshot(ctx context.Context, scope Scope, cid string) (Snapshot, error) {
	if !wire.ValidID(cid) {
		return Snapshot{}, apperr.ErrNotFound
	}
	return s.store.ConversationSnapshot(ctx, scope, cid)
}

func (s *Service) Events(ctx context.Context, scope Scope, cid string, after int64, through *int64) (EventPage, error) {
	if !wire.ValidID(cid) {
		return EventPage{}, apperr.ErrNotFound
	}
	return s.store.ConversationEvents(ctx, scope, cid, after, through)
}

// WaitForEvents performs an initial read without holding any SQLite transaction
// across the wait. Remaining context headroom is recomputed right before parking
// so a slow initial read cannot eat into the post-wait recheck budget. When
// waited is true, callers must materialize the final page with an AuthGuard and
// re-verify external admission before writing the HTTP response.
func (s *Service) WaitForEvents(ctx context.Context, scope Scope, cid string, after int64, wait, headroom time.Duration) (EventPage, bool, error) {
	if !wire.ValidID(cid) {
		return EventPage{}, false, apperr.ErrNotFound
	}
	if wait <= 0 {
		page, err := s.store.ConversationEvents(ctx, scope, cid, after, nil)
		return page, false, err
	}
	waiter, ch := s.eventHub.acquire(scope.WorkerID, cid)
	defer s.eventHub.release(scope.WorkerID, cid, waiter)
	page, err := s.store.ConversationEvents(ctx, scope, cid, after, nil)
	if err != nil || len(page.Events) > 0 {
		return page, false, err
	}
	effWait := wait
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline) - headroom
		if remaining <= 0 {
			return page, false, nil
		}
		if remaining < effWait {
			effWait = remaining
		}
	}
	if !s.eventHub.tryPark() {
		return page, false, nil
	}
	defer s.eventHub.unpark()
	timer := time.NewTimer(effWait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return EventPage{}, false, ctx.Err()
	case <-ch:
	case <-timer.C:
	}
	if err := ctx.Err(); err != nil {
		return EventPage{}, false, err
	}
	return page, true, nil
}

func (s *Service) Control(ctx context.Context, scope Scope, rid string, c wire.Control) error {
	if !wire.ValidID(c.ConversationID) || !wire.ValidID(rid) {
		return apperr.ErrNotFound
	}
	if !ValidControl(c) {
		return apperr.ErrInvalid
	}
	job, replay, err := s.store.ConversationControl(ctx, scope, rid, c)
	if err != nil || (replay && (c.Action != "cancel" || job.CancelConfirmed)) {
		return err
	}
	// Older CP versions recorded the receipt fingerprint without the cancel
	// fence. Replaying such a receipt can install the fence without redelivery.
	if !replay {
		if !s.Enabled() || job.PodUID == "" || job.PodUID != scope.PodUID || job.Revision == 0 {
			return apperr.ErrConflict
		}
		target, err := s.workers.Target(ctx, job)
		if err != nil {
			return fmt.Errorf("control target no longer proven: %w", errors.Join(apperr.ErrConflict, err))
		}
		if target.PodUID() != job.PodUID {
			return apperr.ErrConflict
		}
		// Explicit commands need a separately bound Run; steering is only text.
		if c.Action == "steer" && wire.ReservedRunCommand(c.Input) {
			return apperr.ErrConflict
		}
		controller, ok := target.(interface {
			Control(context.Context, string, wire.Control) error
		})
		if !ok {
			return apperr.ErrConflict
		}
		if err := controller.Control(ctx, rid, c); err != nil {
			return err
		}
	}
	// The Worker has already saved the affirmative receipt. A lost CP response
	// can recover the same receipt without asking the SDK to apply it again.
	if err := s.store.RecordConversationControl(ctx, job, c); err != nil {
		if errors.Is(err, apperr.ErrConflict) {
			return err
		}
		return fmt.Errorf("could not confirm control receipt: %w", apperr.ErrConflict)
	}
	s.notifyConversationEvents(job.ConversationID)
	s.wakeDispatcher()
	return nil
}

func ValidControl(c wire.Control) bool {
	if !wire.ValidID(c.ConversationID) || !requestKey.MatchString(c.MessageID) {
		return false
	}
	switch c.Action {
	case "steer":
		return strings.TrimSpace(c.Input) != "" && len(c.Input) <= MaxInput && c.CallID == "" && c.Decision == ""
	case "cancel":
		return c.Input == "" && c.CallID == "" && c.Decision == ""
	case "permission":
		return c.Input == "" && requestKey.MatchString(c.CallID) && (c.Decision == "allow" || c.Decision == "deny")
	}
	return false
}

func ControlFingerprint(c wire.Control) string {
	data, _ := json.Marshal(c)
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

func Active(status string) bool {
	return status == Accepted || status == Dispatching || status == Running
}
