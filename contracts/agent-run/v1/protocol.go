// Package v1 defines the private CP-to-Worker Agent Run contract.
package v1

import (
	"encoding/json"
	"regexp"
	"time"
)

const (
	Path            = "/v1/agent-runs/"
	PodHeader       = "X-AP-Pod-UID"
	UnclaimedHeader = "X-AP-Run-Unclaimed"
	IdentityPrefix  = "spiffe://agent-platform/worker-bridge/"
	RunIdentity     = IdentityPrefix + "run-control-plane"
	MaxManifest     = 640 << 10 // includes JSON escaping of input and instructions
	MaxReport       = 128 << 10
	RunTimeout      = 10 * time.Minute
	MaxEventBytes   = 800 << 10 // fits a fully escaped report plus metadata
	EventPageBytes  = 1 << 20
	EventPageCount  = 64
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
}

type Control struct {
	ConversationID string `json:"conversationId"`
	MessageID      string `json:"messageId"`
	Action         string `json:"action"`
	Input          string `json:"input,omitempty"`
	CallID         string `json:"callId,omitempty"`
	Decision       string `json:"decision,omitempty"`
}

// Frame carries runner observations and acknowledgements over local NDJSON.
type Frame struct {
	Type      string `json:"type"`
	Report    string `json:"report,omitempty"`
	Failure   string `json:"failure,omitempty"`
	Event     *Event `json:"event,omitempty"`
	MessageID string `json:"messageId,omitempty"`
}
