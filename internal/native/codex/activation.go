package codex

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ErrActivationUnknown means the worker's effects could not be confirmed.
var ErrActivationUnknown = errors.New("catalog activation unknown")

// ActivationOutcome reports observation, not inference availability.
type ActivationOutcome struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}
type DirectoryActivation struct {
	ActivationOutcome
	CWD string `json:"cwd"`
}
type SessionActivation struct {
	ActivationOutcome
	AgentID string `json:"agentId"`
	CWD     string `json:"cwd"`
}

// CatalogActivation is transient evidence from one target worker, retained only in audit.
type CatalogActivation struct {
	CatalogSHA256 string                `json:"catalogSHA256"`
	File          ActivationOutcome     `json:"file"`
	Discovery     ActivationOutcome     `json:"discovery"`
	Directories   []DirectoryActivation `json:"directories"`
	Sessions      []SessionActivation   `json:"sessions"`
}

// Status does not turn a successful directory refresh into successful session reloads.
func (r CatalogActivation) Status() string {
	if r.File.Status == "unknown" || r.Discovery.Status == "unknown" {
		return "unknown"
	}
	if r.File.Status != "succeeded" || r.Discovery.Status != "succeeded" {
		return "failed"
	}
	succeeded, incomplete := false, false
	for _, d := range r.Directories {
		if d.Status == "unknown" {
			return "unknown"
		}
		succeeded = succeeded || d.Status == "succeeded"
		incomplete = incomplete || d.Status != "succeeded"
	}
	for _, s := range r.Sessions {
		if s.Status == "unknown" {
			return "unknown"
		}
		if s.Status == "skipped" && s.Reason == "next-start" {
			continue
		}
		succeeded = succeeded || s.Status == "succeeded"
		incomplete = incomplete || s.Status != "succeeded"
	}
	if !succeeded {
		return "failed"
	}
	if incomplete {
		return "partial"
	}
	return "activated"
}

func decodeCatalogActivation(raw json.RawMessage, expectedSHA string) (*CatalogActivation, error) {
	var r CatalogActivation
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("unmarshal catalog activation: %w", err)
	}
	valid := func(o ActivationOutcome) bool {
		return o.Status == "succeeded" || o.Status == "failed" || o.Status == "unknown" || o.Status == "skipped"
	}
	if r.CatalogSHA256 != expectedSHA || !valid(r.File) || r.File.Status == "skipped" || !valid(r.Discovery) || r.Directories == nil || r.Sessions == nil {
		return nil, fmt.Errorf("catalog activation unconfirmed (incompatible worker result); Pod preserved")
	}
	directories := make(map[string]string, len(r.Directories))
	for _, d := range r.Directories {
		if _, duplicate := directories[d.CWD]; duplicate || d.CWD == "" || !valid(d.ActivationOutcome) {
			return nil, fmt.Errorf("invalid catalog directory evidence")
		}
		directories[d.CWD] = d.Status
	}
	if r.Discovery.Status == "succeeded" && (r.File.Status != "succeeded" && r.File.Status != "unknown" || len(directories) == 0) {
		return nil, fmt.Errorf("missing catalog directory evidence")
	}
	sessions := make(map[string]bool, len(r.Sessions))
	for _, s := range r.Sessions {
		if sessions[s.AgentID] || s.AgentID == "" || s.CWD == "" || !valid(s.ActivationOutcome) || s.Status == "succeeded" && directories[s.CWD] != "succeeded" {
			return nil, fmt.Errorf("invalid catalog session evidence")
		}
		sessions[s.AgentID] = true
	}
	return &r, nil
}
