package omp

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ErrActivationUnknown means the worker's effects could not be confirmed.
var ErrActivationUnknown = errors.New("omp: activation unknown")

// StageOutcome reports observation of one apply stage. Status vocabulary is
// shared with the worker IPC contract: succeeded/failed/unknown/skipped.
type StageOutcome struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type DirectoryOutcome struct {
	StageOutcome
	CWD string `json:"cwd"`
}

type SessionOutcome struct {
	StageOutcome
	AgentID string `json:"agentId"`
	CWD     string `json:"cwd"`
}

// Activation is transient evidence from one target worker; only sanitized
// evidence is retained in audit records.
type Activation struct {
	ConfigSHA256 string             `json:"configSHA256"`
	ModelsSHA256 string             `json:"modelsSHA256"`
	File         StageOutcome       `json:"file"`
	Discovery    StageOutcome       `json:"discovery"`
	Directories  []DirectoryOutcome `json:"directories"`
	Sessions     []SessionOutcome   `json:"sessions"`
}

// Status derives the aggregate HTTP vocabulary. File and provider-directory
// confirmation are prerequisites; a successful refresh with no matching sessions
// is still activated (no-match is not a failure).
func (r Activation) Status() string {
	if r.File.Status == "unknown" || r.Discovery.Status == "unknown" {
		return "unknown"
	}
	if !stageOK(r.File.Status) || !stageOK(r.Discovery.Status) {
		return "failed"
	}
	failed := false
	succeeded := false
	for _, d := range r.Directories {
		switch d.Status {
		case "unknown":
			return "unknown"
		case "failed":
			failed = true
		case "succeeded":
			succeeded = true
		}
	}
	for _, s := range r.Sessions {
		switch s.Status {
		case "unknown":
			return "unknown"
		case "failed":
			failed = true
		case "succeeded":
			succeeded = true
		}
	}
	if !failed {
		return "activated"
	}
	if succeeded {
		return "partial"
	}
	return "failed"
}

func stageOK(status string) bool { return status == "succeeded" || status == "skipped" }

func decodeActivation(raw json.RawMessage, configSHA256, modelsSHA256 string) (*Activation, error) {
	var result Activation
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("unmarshal omp activation: %w", err)
	}
	valid := func(outcome StageOutcome) bool {
		switch outcome.Status {
		case "succeeded", "failed", "unknown", "skipped":
			return true
		}
		return false
	}
	if result.ConfigSHA256 != configSHA256 || result.ModelsSHA256 != modelsSHA256 ||
		!valid(result.File) || !valid(result.Discovery) ||
		result.Directories == nil || result.Sessions == nil {
		return nil, fmt.Errorf("omp activation unconfirmed (incompatible worker result); Pod preserved")
	}
	directories := make(map[string]string, len(result.Directories))
	for _, directory := range result.Directories {
		if directory.CWD == "" || !valid(directory.StageOutcome) {
			return nil, fmt.Errorf("invalid omp directory evidence")
		}
		if _, duplicate := directories[directory.CWD]; duplicate {
			return nil, fmt.Errorf("duplicate omp directory evidence")
		}
		directories[directory.CWD] = directory.Status
	}
	sessions := make(map[string]bool, len(result.Sessions))
	for _, session := range result.Sessions {
		if session.AgentID == "" || session.CWD == "" || !valid(session.StageOutcome) {
			return nil, fmt.Errorf("invalid omp session evidence")
		}
		if sessions[session.AgentID] {
			return nil, fmt.Errorf("duplicate omp session evidence")
		}
		sessions[session.AgentID] = true
		if session.Status == "succeeded" && directories[session.CWD] != "succeeded" {
			return nil, fmt.Errorf("omp session reload lacks successful directory evidence")
		}
	}
	return &result, nil
}
