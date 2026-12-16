// Package v1 defines the private CP-to-Worker Agent Run contract.
package v1

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	Path                      = "/v1/agent-runs/"
	PodHeader                 = "X-AP-Pod-UID"
	UnclaimedHeader           = "X-AP-Run-Unclaimed"
	ControlRevisionHeader     = "X-AP-Run-Revision"
	ControlContentHeader      = "X-AP-Run-Content"
	CancelledBeforePrompt     = "cancelled_before_prompt"
	IdentityPrefix            = "spiffe://agent-platform/worker-bridge/"
	RunIdentity               = IdentityPrefix + "run-control-plane"
	MaxManifest               = 640 << 10 // includes JSON escaping of input and instructions
	MaxReport                 = 128 << 10
	RunTimeout                = 10 * time.Minute
	MaxEventBytes             = 800 << 10 // fits a fully escaped report plus metadata
	EventPageBytes            = 1 << 20
	EventPageCount            = 64
	MaxArtifactSize           = 1 << 20
	MaxArtifacts              = 8
	ReportTool                = "save_report"
	ReportCapability          = "X-AP-Save-Report"
	RunCommandsCapability     = "X-AP-Run-Commands"
	RunCommandsV2Capability   = "X-AP-Run-Commands-V2"
	CustomRuntimeCapability   = "X-AP-Custom-Runtime-Version"
	CustomMCPCapability       = "X-AP-Custom-MCP-Configured"
	ThinkingLevelCapability   = "X-AP-Thinking-Level"
	PolicyOverridesCapability = "X-AP-Tool-Policy-Overrides"
	SkillDirsCapability       = "X-AP-Custom-Skill-Dirs"
	ThinkingLevelUnsupported  = "thinking_level_unsupported"
	RunCommandInvalid         = "run_command_invalid"
	RunCommandNotSelected     = "run_command_not_selected"
	UnsupportedTransport      = "unsupported_transport"
	MCPSourceUnavailable      = "mcp_source_unavailable"
	MCPSourceInvalid          = "mcp_source_invalid"
	MCPToolNotSelected        = "mcp_tool_not_selected"
	MCPPolicyDenied           = "mcp_policy_denied"
	MCPApprovalDenied         = "mcp_approval_denied"
	MCPConnectionFailed       = "mcp_connection_failed"
	MCPToolUnavailable        = "mcp_tool_unavailable"
	MCPCallFailed             = "mcp_call_failed"
	MCPEventUnavailable       = "mcp_event_unavailable"
	MCPResultUnknown          = "mcp_result_unknown"
	MCPSummaryUnavailable     = "mcp_summary_unavailable"
	Interactive               = "interactive"
	Unattended                = "unattended"
)

// ReportApprovalRequiredBeforePrompt means an explicit unattended report
// command was refused before the runner could change conversation history.
const ReportApprovalRequiredBeforePrompt = "save_report_approval_required_before_prompt"

var identifier = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

func ValidID(id string) bool { return identifier.MatchString(id) }

type Manifest struct {
	ConversationID     string            `json:"conversationId"`
	RunID              string            `json:"runId"`
	PreviousRunID      string            `json:"previousRunId,omitempty"`
	DefinitionID       string            `json:"definitionId"`
	Revision           int64             `json:"revision"`
	ContentID          string            `json:"contentId"`
	Model              string            `json:"model"`
	SystemInstructions string            `json:"systemInstructions"`
	Input              string            `json:"input"`
	Tools              []string          `json:"tools"`
	NativeTools        []string          `json:"nativeTools,omitempty"`
	ToolPolicies       map[string]string `json:"toolPolicies,omitempty"`
	Skills             map[string]string `json:"skills,omitempty"`
	MCPTools           []MCPToolRef      `json:"mcpTools,omitempty"`
	Mode               string            `json:"mode,omitempty"`
	VolumeUID          string            `json:"volumeUid,omitempty"`
	RuntimeVersion     string            `json:"runtimeVersion,omitempty"`
	ThinkingLevel      string            `json:"thinkingLevel,omitempty"`
}

// Empty keeps the SDK default (including restored history) on legacy Runs.
func ValidThinkingLevel(level string) bool {
	switch level {
	case "", "off", "minimal", "low", "medium", "high", "xhigh", "max", "auto":
		return true
	default:
		return false
	}
}

// RequiresRunCommands matches features older runners reject or send as text.
func (m Manifest) RequiresRunCommands() bool {
	return len(m.Skills) != 0 || m.Input == "/compact" || len(m.Tools) != 0 && explicitReport.MatchString(m.Input)
}

const ManagedSelectionVersion = "ap-custom/v2"

func ToolAvailableForMode(policy, mode string) bool {
	return policy == "allow" || policy == "ask" && mode == Interactive
}

func ReportVolumeRequired(runtimeVersion, reportPolicy, mode string) bool {
	if runtimeVersion == ManagedSelectionVersion {
		return ToolAvailableForMode(reportPolicy, mode)
	}
	return reportPolicy != ""
}

// RequiresRunCommandsV2 covers every reserved command, including malformed input.
func (m Manifest) RequiresRunCommandsV2() bool {
	if m.RuntimeVersion != ManagedSelectionVersion {
		return len(m.MCPTools) != 0 || ReservedRunCommand(m.Input)
	}
	for _, ref := range m.MCPTools {
		if ToolAvailableForMode(ref.Policy, m.Mode) {
			return true
		}
	}
	return ReservedRunCommand(m.Input)
}

type MCPToolRef struct {
	SourceID string `json:"sourceId"`
	ToolName string `json:"toolName"`
	Policy   string `json:"policy"`
}

func RegisteredMCPTool(registered []MCPToolRef, ref MCPToolRef) bool {
	for _, entry := range registered {
		if entry.SourceID == ref.SourceID && entry.ToolName == ref.ToolName {
			return true
		}
	}
	return false
}

func ValidToolPolicy(policy string) bool {
	return policy == "allow" || policy == "ask" || policy == "deny"
}

var mcpSourceID = regexp.MustCompile(`^mcp-[0-9a-f]{24}$`)
var mcpToolName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
var skillName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

func ValidSkillName(name string) bool { return skillName.MatchString(name) }

const MaxMCPTools = 32

func ValidMCPTools(refs []MCPToolRef) bool {
	if len(refs) > MaxMCPTools {
		return false
	}
	seen := make(map[[2]string]struct{}, len(refs))
	for _, ref := range refs {
		if !mcpSourceID.MatchString(ref.SourceID) || !mcpToolName.MatchString(ref.ToolName) ||
			!ValidToolPolicy(ref.Policy) {
			return false
		}
		key := [2]string{ref.SourceID, ref.ToolName}
		if _, ok := seen[key]; ok {
			return false
		}
		seen[key] = struct{}{}
	}
	return true
}

type RunCommand struct {
	Kind      string
	Name      string
	SourceID  string
	Text      string
	Arguments json.RawMessage
}

var ErrInvalidRunCommand = errors.New("invalid reserved run command")

// Keep command boundaries aligned with the runner's ECMAScript whitespace.
func commandSpace(r rune) bool {
	return r >= '\t' && r <= '\r' || unicode.Is(unicode.Zs, r) || r == '\u2028' || r == '\u2029' || r == '\ufeff'
}

func ReservedRunCommand(input string) bool {
	for _, prefix := range [...]string{"/compact", "/skill", "/tool", "/mcp"} {
		tail, ok := strings.CutPrefix(input, prefix)
		if ok {
			r, _ := utf8.DecodeRuneInString(tail)
			return tail == "" || r == ':' || commandSpace(r)
		}
	}
	return false
}

// ParseRunCommand leaves ordinary input untouched; the zero Kind distinguishes it.
func ParseRunCommand(input string) (RunCommand, error) {
	if !ReservedRunCommand(input) {
		return RunCommand{}, nil
	}
	if input == "/compact" {
		return RunCommand{Kind: "compact"}, nil
	}
	head, text := input, ""
	if i := strings.IndexFunc(input, commandSpace); i >= 0 {
		head, text = input[:i], strings.TrimLeftFunc(input[i:], commandSpace)
	}
	switch kind, name, _ := strings.Cut(head[1:], ":"); kind {
	case "skill":
		if skillName.MatchString(name) {
			return RunCommand{Kind: kind, Name: name, Text: text}, nil
		}
	case "tool":
		if customToolName.MatchString(name) && text != "" {
			return RunCommand{Kind: kind, Name: name, Text: text}, nil
		}
	case "mcp":
		source, tool, _ := strings.Cut(name, ":")
		if mcpSourceID.MatchString(source) && mcpToolName.MatchString(tool) {
			if text == "" {
				text = "{}"
			}
			if args := json.RawMessage(text); text[0] == '{' && json.Valid(args) {
				return RunCommand{Kind: kind, SourceID: source, Name: tool, Arguments: args}, nil
			}
		}
	}
	return RunCommand{}, ErrInvalidRunCommand
}

// Match the runner's ECMAScript whitespace semantics.
var explicitReport = regexp.MustCompile("^/tool:save_report[\\t\\n\\v\\f\\r\\p{Zs}\\x{2028}\\x{2029}\\x{FEFF}]+[^\\t\\n\\v\\f\\r\\p{Zs}\\x{2028}\\x{2029}\\x{FEFF}]")

var customToolName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func ValidLegacyTools(tools []string, policies map[string]string) bool {
	return (len(tools) == 0 || len(tools) == 1 && tools[0] == ReportTool) && ValidTools(tools, policies)
}

func ValidTools(tools []string, policies map[string]string) bool {
	if tools == nil || len(tools) != len(policies) || len(tools) > 32 {
		return false
	}
	seen := make(map[string]bool, len(tools))
	for _, name := range tools {
		if seen[name] || !customToolName.MatchString(name) {
			return false
		}
		if !ValidToolPolicy(policies[name]) {
			return false
		}
		seen[name] = true
	}
	return true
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
	RunID          string     `json:"runId"`
	PodUID         string     `json:"podUid"`
	Revision       int64      `json:"revision"`
	ContentID      string     `json:"contentId"`
	RuntimeVersion string     `json:"runtimeVersion,omitempty"`
	Status         string     `json:"status"`
	Report         string     `json:"report,omitempty"`
	Failure        string     `json:"failure,omitempty"`
	EventCursor    int64      `json:"eventCursor,omitempty"`
	MoreEvents     bool       `json:"moreEvents,omitempty"`
	Events         []Event    `json:"events,omitempty"`
	Artifacts      []Artifact `json:"artifacts,omitempty"`
}

type Event struct {
	Seq       int64           `json:"seq"`
	RunID     string          `json:"runId"`
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Text      *string         `json:"text,omitempty"`
	TextDelta *string         `json:"textDelta,omitempty"`
	Status    string          `json:"status,omitempty"`
	Revision  int64           `json:"revision,omitempty"`
	ToolName  string          `json:"toolName,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	Output    json.RawMessage `json:"output,omitempty"`
	Usage     *Usage          `json:"usage,omitempty"`
}

// Usage is SDK-reported metadata on an assistant item. An absent count is unknown.
type Usage struct {
	InputTokens             *int64 `json:"inputTokens,omitempty"`
	OutputTokens            *int64 `json:"outputTokens,omitempty"`
	CacheReadTokens         *int64 `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens        *int64 `json:"cacheWriteTokens,omitempty"`
	ContextWindowUsedTokens *int64 `json:"contextWindowUsedTokens,omitempty"`
	ContextWindowMaxTokens  *int64 `json:"contextWindowMaxTokens,omitempty"`
	ThinkingLevel           string `json:"thinkingLevel,omitempty"`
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
	Type      string            `json:"type"`
	Report    string            `json:"report,omitempty"`
	Failure   string            `json:"failure,omitempty"`
	Event     *Event            `json:"event,omitempty"`
	MessageID string            `json:"messageId,omitempty"`
	Artifact  *ArtifactManifest `json:"artifact,omitempty"`
}
