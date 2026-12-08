// Package v1 defines the private CP-to-Worker Agent Run contract.
package v1

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
	"time"
)

const (
	Path            = "/v1/agent-runs/"
	PodHeader       = "X-AP-Pod-UID"
	UnclaimedHeader = "X-AP-Run-Unclaimed"
	ControlRevisionHeader = "X-AP-Run-Revision"
	ControlContentHeader  = "X-AP-Run-Content"
	CancelledBeforePrompt = "cancelled_before_prompt"
	IdentityPrefix  = "spiffe://agent-platform/worker-bridge/"
	RunIdentity     = IdentityPrefix + "run-control-plane"
	MaxManifest     = 640 << 10 // includes JSON escaping of input and instructions
	MaxReport       = 128 << 10
	RunTimeout      = 10 * time.Minute
	MaxEventBytes   = 800 << 10 // fits a fully escaped report plus metadata
	EventPageBytes  = 1 << 20
	EventPageCount  = 64
	MaxArtifactSize  = 1 << 20
	MaxArtifacts     = 8
	ReportTool       = "save_report"
	ReportCapability = "X-AP-Save-Report"
	RunCommandsCapability = "X-AP-Run-Commands"
	Interactive      = "interactive"
	Unattended       = "unattended"
)

var identifier = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

func ValidID(id string) bool { return identifier.MatchString(id) }

type Manifest struct {
	ConversationID     string   `json:"conversationId"`
	RunID              string   `json:"runId"`
	PreviousRunID      string   `json:"previousRunId,omitempty"`
	DefinitionID       string   `json:"definitionId"`
	Revision           int64    `json:"revision"`
	ContentID          string   `json:"contentId"`
	Model              string   `json:"model"`
	SystemInstructions string   `json:"systemInstructions"`
	Input              string   `json:"input"`
	Tools              []string `json:"tools"`
	ToolPolicies       map[string]string `json:"toolPolicies,omitempty"`
	Skills             map[string]string `json:"skills,omitempty"`
	Mode               string            `json:"mode,omitempty"`
	VolumeUID          string            `json:"volumeUid,omitempty"`
}

// RequiresRunCommands matches features older runners reject or send as text.
func (m Manifest) RequiresRunCommands() bool {
	return len(m.Skills) != 0 || m.Input == "/compact" || len(m.Tools) != 0 && explicitReport.MatchString(m.Input)
}

// Match the runner's ECMAScript whitespace semantics.
var explicitReport = regexp.MustCompile("^/tool:save_report[\\t\\n\\v\\f\\r\\p{Zs}\\x{2028}\\x{2029}\\x{FEFF}]+[^\\t\\n\\v\\f\\r\\p{Zs}\\x{2028}\\x{2029}\\x{FEFF}]")

func ValidTools(tools []string, policies map[string]string) bool {
	if tools == nil || len(tools) != len(policies) {
		return false
	}
	if len(tools) == 0 {
		return true
	}
	if len(tools) != 1 || tools[0] != ReportTool {
		return false
	}
	switch policies[ReportTool] {
	case "allow", "ask", "deny":
		return true
	default:
		return false
	}
}

type Artifact struct {
	ID     string `json:"artifactId"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}


var digest = regexp.MustCompile(`^[a-f0-9]{64}$`)
var callID = regexp.MustCompile(`^[!-~]{1,128}$`)

func ValidCallID(id string) bool { return callID.MatchString(id) }

func (a Artifact) Valid() bool {
	return digest.MatchString(a.ID) && digest.MatchString(a.SHA256) && ValidArtifactName(a.Name) &&
		a.Size >= 0 && a.Size <= MaxArtifactSize
}

func ValidArtifactName(name string) bool {
	return len(name) <= 255 && len(name) > len(".md") && utf8.ValidString(name) &&
		strings.HasSuffix(name, ".md") && strings.TrimSpace(name) == name && strings.TrimSpace(strings.TrimSuffix(name, ".md")) != "" &&
		!strings.ContainsAny(name, `/\:`) && strings.IndexFunc(name, func(r rune) bool {
			return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
		}) == -1
}
type ArtifactManifest struct {
	Artifact
	CallID string `json:"callId"`
}

type ArtifactQuery struct {
	ConversationID string `json:"conversationId"`
	VolumeUID      string `json:"volumeUid"`
}

const (
	Starting  = "starting"
	Running   = "running"
	Succeeded = "succeeded"
	Failed    = "failed"
	Unknown   = "unknown"
	Cancelled = "cancelled"
)

type Observation struct {
	RunID       string  `json:"runId"`
	PodUID      string  `json:"podUid"`
	Revision    int64   `json:"revision"`
	ContentID   string  `json:"contentId"`
	Status      string  `json:"status"`
	Report      string  `json:"report,omitempty"`
	Failure     string  `json:"failure,omitempty"`
	EventCursor int64   `json:"eventCursor,omitempty"`
	MoreEvents  bool    `json:"moreEvents,omitempty"`
	Events      []Event `json:"events,omitempty"`
	Artifacts   []Artifact `json:"artifacts,omitempty"`
}

type Event struct {
	Seq      int64           `json:"seq"`
	RunID    string          `json:"runId"`
	Type     string          `json:"type"`
	ID       string          `json:"id"`
	Text     *string         `json:"text,omitempty"`
	Status   string          `json:"status,omitempty"`
	Revision int64           `json:"revision,omitempty"`
	ToolName string          `json:"toolName,omitempty"`
	Input    json.RawMessage `json:"input,omitempty"`
	Output   json.RawMessage `json:"output,omitempty"`
	Usage    *Usage          `json:"usage,omitempty"`
}

// Usage is SDK-reported metadata on an assistant item. An absent count is unknown.
type Usage struct {
	InputTokens            *int64 `json:"inputTokens,omitempty"`
	OutputTokens           *int64 `json:"outputTokens,omitempty"`
	CacheReadTokens        *int64 `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens       *int64 `json:"cacheWriteTokens,omitempty"`
	ContextWindowUsedTokens *int64 `json:"contextWindowUsedTokens,omitempty"`
	ContextWindowMaxTokens *int64 `json:"contextWindowMaxTokens,omitempty"`
	ThinkingLevel          string `json:"thinkingLevel,omitempty"`
}

type Control struct {
	ConversationID string `json:"conversationId"`
	MessageID      string `json:"messageId"`
	Action         string `json:"action"`
	Input          string `json:"input,omitempty"`
	CallID         string `json:"callId,omitempty"`
	Decision       string `json:"decision,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

// Frame carries runner observations and acknowledgements over local NDJSON.
type Frame struct {
	Type      string `json:"type"`
	Report    string `json:"report,omitempty"`
	Failure   string `json:"failure,omitempty"`
	Event     *Event `json:"event,omitempty"`
	MessageID string `json:"messageId,omitempty"`
	Artifact  *ArtifactManifest `json:"artifact,omitempty"`
}
