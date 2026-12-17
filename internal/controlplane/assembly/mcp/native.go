package mcp

import (
	"context"
	"encoding/json"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/workercontract/residentagents"
)

// NativeEntry describes file configuration, never a successful tool connection.
type NativeEntry struct {
	Name      string        `json:"name"`
	Source    string        `json:"source"`
	State     string        `json:"state"`
	Supported bool          `json:"supported"`
	Config    *NativeConfig `json:"config,omitempty"`
}
type NativeConfig struct {
	Transport string            `json:"transport"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	CWD       string            `json:"cwd,omitempty"`
	URL       string            `json:"url,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
}
type NativeAgent struct {
	Status         string        `json:"status"`
	Entries        []NativeEntry `json:"entries"`
	Connection     string        `json:"connection"`
	AcceptedDigest string        `json:"acceptedDigest,omitempty"`
}
type NativeState struct {
	Ready  bool                   `json:"ready"`
	Busy   bool                   `json:"busy"`
	Agents map[string]NativeAgent `json:"agents"`
}

// Native performs a bounded read only. It neither reconciles nor replays writes.
func (s *Service) Native(ctx context.Context, id, agent string) (NativeState, error) {
	out := NativeState{Agents: map[string]NativeAgent{}}
	if agent != "" && !validAgent(agent) {
		return out, apperr.ErrInvalid
	}
	facts, err := s.environment.MCPFacts(ctx, id)
	if err != nil {
		return out, err
	}
	if !facts.Running || s.runtime == nil {
		return out, apperr.ErrConflict
	}
	targets := []string{}
	for _, target := range residentagents.Default().MCPIDs() {
		if (agent == "" || agent == target) && facts.Agents[target] {
			targets = append(targets, target)
		}
	}
	if len(targets) == 0 {
		return out, apperr.ErrInvalid
	}
	accepted, err := s.store.GetMCPState(ctx, id)
	if err != nil {
		return out, err
	}
	for _, target := range targets {
		out.Agents[target] = NativeAgent{Status: "unknown", Entries: []NativeEntry{}, Connection: "unknown"}
	}
	readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	raw, err := s.runtime.Call(readCtx, id, "mcp/inspect", map[string]any{"agents": targets})
	var observed NativeState
	if err != nil || json.Unmarshal(raw, &observed) != nil {
		return out, nil
	}
	out.Ready, out.Busy = observed.Ready, observed.Busy
	for _, target := range targets {
		value, ok := observed.Agents[target]
		if !ok || value.Status != "current" {
			continue
		}
		value.Connection = "unknown"
		if value.Entries == nil {
			value.Entries = []NativeEntry{}
		}
		for i := range value.Entries {
			entry := &value.Entries[i]
			if entry.Source != "platform" {
				entry.Source = "native"
			}
			if entry.State != "current" && entry.State != "missing" {
				entry.State = "different"
			}
			if c := entry.Config; c != nil {
				if c.Command != "" {
					c.Command = Mask
				}
				if c.CWD != "" {
					c.CWD = Mask
				}
				if c.URL != "" {
					c.URL = Mask
				}
				for j := range c.Args {
					c.Args[j] = Mask
				}
				c.Env, c.Headers = maskMap(c.Env), maskMap(c.Headers)
			}
		}
		if value.AcceptedDigest != accepted.Digest {
			value.Status = "unknown"
			for i := range value.Entries {
				if value.Entries[i].Source == "platform" {
					value.Entries[i].State = "different"
				}
			}
		}
		out.Agents[target] = value
	}
	return out, nil
}
