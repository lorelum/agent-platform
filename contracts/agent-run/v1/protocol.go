// Package v1 defines the private CP-to-Worker Agent Run contract.
package v1

import (
	"regexp"
	"time"
)

const (
	Path           = "/v1/agent-runs/"
	PodHeader      = "X-AP-Pod-UID"
	IdentityPrefix = "spiffe://agent-platform/worker-bridge/"
	RunIdentity    = IdentityPrefix + "run-control-plane"
	MaxManifest    = 640 << 10 // includes JSON escaping of input and instructions
	MaxReport      = 128 << 10
	RunTimeout     = 10 * time.Minute
)

var identifier = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

func ValidID(id string) bool { return identifier.MatchString(id) }

type Manifest struct {
	ConversationID     string   `json:"conversationId"`
	RunID              string   `json:"runId"`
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
)

type Observation struct {
	RunID     string `json:"runId"`
	PodUID    string `json:"podUid"`
	Revision  int64  `json:"revision"`
	ContentID string `json:"contentId"`
	Status    string `json:"status"`
	Report    string `json:"report,omitempty"`
	Failure   string `json:"failure,omitempty"`
}

// Frame is the local one-shot runner's NDJSON output. The host sends a single
// input line in response to ready; the runner then emits exactly one terminal frame.
type Frame struct {
	Type    string `json:"type"`
	Report  string `json:"report,omitempty"`
	Failure string `json:"failure,omitempty"`
}
