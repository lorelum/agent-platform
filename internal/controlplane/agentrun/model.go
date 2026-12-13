// Package agentrun owns published definitions, accepted runs, and their reports.
package agentrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
)

const (
	Accepted    = "accepted"
	Dispatching = "dispatching"
	Running     = "running"
	Succeeded   = "succeeded"
	Failed      = "failed"
	Unknown     = "unknown"
	Cancelled   = wire.Cancelled
)

const (
	MaxInput        = 64 << 10
	MaxInstructions = 32 << 10
)

var definitionID = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
var workerID = regexp.MustCompile(`^ctr-[a-f0-9]{12}$`)
var modelID = regexp.MustCompile(`^[a-zA-Z0-9._-]+/[a-zA-Z0-9._:/-]+$`)
var requestKey = regexp.MustCompile(`^[!-~]{1,128}$`)

// Definition contains only explicitly selected SDK inputs.
type Definition struct {
	Model              string            `json:"model"`
	SystemInstructions string            `json:"systemInstructions"`
	Tools              []string          `json:"tools"`
	NativeTools        []string          `json:"nativeTools,omitempty"`
	ToolPolicies       map[string]string `json:"toolPolicies,omitempty"`
	Skills             map[string]string `json:"skills,omitempty"`
	MCPTools           []wire.MCPToolRef `json:"mcpTools,omitempty"`
	RuntimeVersion     string            `json:"runtimeVersion,omitempty"`
	ThinkingLevel      string            `json:"thinkingLevel,omitempty"`
}

func (d Definition) NeedsReportVolume(mode string) bool {
	return d.RuntimeVersion == customruntime.LegacyVersion || wire.ReportVolumeRequired(d.RuntimeVersion, d.ToolPolicies[wire.ReportTool], mode)
}

func (d Definition) Validate(id string) error {
	validTools := wire.ValidLegacyTools
	if d.RuntimeVersion == customruntime.Version {
		validTools = wire.ValidTools
	}
	if !definitionID.MatchString(id) || len(d.Model) > 256 || !modelID.MatchString(d.Model) ||
		strings.TrimSpace(d.SystemInstructions) == "" || len(d.SystemInstructions) > MaxInstructions || !validTools(d.Tools, d.ToolPolicies) {
		return fmt.Errorf("definition requires a valid ID, provider/model, systemInstructions, and explicit registered tools with policies: %w", apperr.ErrInvalid)
	}
	if d.ThinkingLevel != "" && (d.RuntimeVersion == "" || !wire.ValidThinkingLevel(d.ThinkingLevel)) {
		return fmt.Errorf("thinkingLevel requires a managed profile and a supported SDK level: %w", apperr.ErrInvalid)
	}
	if !wire.ValidMCPTools(d.MCPTools) {
		return fmt.Errorf("definition requires unique MCP source/tool references with valid policies: %w", apperr.ErrInvalid)
	}
	size := 0
	for name, text := range d.Skills {
		size += len(name) + len(text)
		if !definitionID.MatchString(name) || (d.RuntimeVersion != customruntime.Version && strings.TrimSpace(text) == "") || size > MaxInstructions || len(d.Skills) > 32 {
			return fmt.Errorf("invalid definition-scoped skill: %w", apperr.ErrInvalid)
		}
	}
	return nil
}

func (d Definition) ContentID() string {
	body, _ := json.Marshal(d) // Definition contains only JSON-compatible fields.
	hash := sha256.Sum256(body)
	return "sha256:" + hex.EncodeToString(hash[:])
}

type Version struct {
	DefinitionID string `json:"definitionId"`
	Revision     int64  `json:"revision"`
	ContentID    string `json:"contentId"`
	Definition
}

type Submission struct {
	DefinitionID string `json:"definitionId"`
	WorkerID     string `json:"workerId"`
	Input        string `json:"input"`
	RequestKey   string `json:"requestKey"`
}

func (s Submission) Validate() error {
	if !definitionID.MatchString(s.DefinitionID) || !workerID.MatchString(s.WorkerID) || !requestKey.MatchString(s.RequestKey) ||
		strings.TrimSpace(s.Input) == "" || len(s.Input) > MaxInput {
		return fmt.Errorf("valid definitionId, workerId, requestKey and input are required: %w", apperr.ErrInvalid)
	}
	return nil
}

type Receipt struct {
	ConversationID string `json:"conversationId"`
	RunID          string `json:"runId"`
}

type RunHistoryItem struct {
	Receipt
	DefinitionID string     `json:"definitionId"`
	ProfileID    string     `json:"profileId,omitempty"`
	WorkerID     string     `json:"workerId"`
	Status       string     `json:"status"`
	Source       string     `json:"source"`
	TriggerKind  string     `json:"triggerKind,omitempty"`
	AcceptedAt   time.Time  `json:"acceptedAt"`
	DispatchAt   *time.Time `json:"dispatchAt,omitempty"`
}

type RunPage struct {
	Items      []RunHistoryItem `json:"items"`
	NextCursor string           `json:"nextCursor,omitempty"`
}

type Run struct {
	Receipt
	DefinitionID           string          `json:"definitionId"`
	WorkerID               string          `json:"workerId"`
	Status                 string          `json:"status"`
	Revision               int64           `json:"revision,omitempty"`
	ContentID              string          `json:"contentId,omitempty"`
	RequiredRuntimeVersion string          `json:"requiredRuntimeVersion,omitempty"`
	ObservedRuntimeVersion string          `json:"observedRuntimeVersion,omitempty"`
	Report                 string          `json:"report,omitempty"`
	Failure                string          `json:"failure,omitempty"`
	Mode                   string          `json:"mode"`
	Source                 string          `json:"source"`
	ProfileID              string          `json:"profileId,omitempty"`
	AcceptedTime           time.Time       `json:"acceptedAt"`
	DispatchTime           *time.Time      `json:"dispatchAt,omitempty"`
	Artifacts              []wire.Artifact `json:"artifacts"`
	Trigger                *Trigger        `json:"trigger,omitempty"`
	VolumeUID              string          `json:"-"`
}

type Job struct {
	Run
	Owner, Input, PodUID   string
	PreviousRunID          string
	WorkerCursor           int64
	CancelConfirmed        bool
	RequiresReport         bool
	AcceptedAt, DispatchAt time.Time
	Draining               bool
}

type Store interface {
	triggerStore
	PublishRunDefinition(context.Context, string, string, Definition) (Version, error)
	AcceptAgentRun(context.Context, string, Submission, bool) (Receipt, bool, error)
	ReplayAgentRun(context.Context, string, Submission) (Receipt, error)
	GetAgentRun(context.Context, string, string) (Run, error)
	ListAgentRuns(context.Context, string, string, string, int) (RunPage, error)
	PendingAgentRuns(context.Context) ([]Job, error)
	BindAgentRun(context.Context, Job, string) (Version, bool, error)
	RecordAgentRun(context.Context, Job, string, string, string) error
	RecordRunObservation(context.Context, Job, string, string, string, []wire.Event, ...wire.Artifact) (bool, error)
	RecordRunArtifacts(context.Context, string, string, string, []wire.Artifact) error
	RunRelease(context.Context, string) (string, bool, error)
	DrainingRuns(context.Context, string) ([]Job, error)
	FinishRunRelease(context.Context, string) error
	AcceptConversationRun(context.Context, Scope, string, ConversationInput, bool) (Receipt, bool, error)
	RunDefinitions(context.Context, Scope) ([]DefinitionSummary, error)
	RunConversations(context.Context, Scope) ([]Conversation, error)
	ConversationSnapshot(context.Context, Scope, string) (Snapshot, error)
	ConversationEvents(context.Context, Scope, string, int64, *int64) (EventPage, error)
	ConversationRevisions(context.Context) (map[string]int64, error)
	ConversationControl(context.Context, Scope, string, wire.Control) (Job, bool, error)
	RecordConversationControl(context.Context, Job, wire.Control) error
}
