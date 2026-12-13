package skills

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

type SkillReceipt struct {
	ID     string `json:"id"`
	Digest string `json:"digest"`
}
type SkillsInspection struct {
	Busy      bool          `json:"busy"`
	Providers []string      `json:"providers"`
	Receipt   *SkillReceipt `json:"receipt"`
}
type SkillsRequest struct {
	Package          string `json:"package"`
	Digest           string `json:"digest"`
	Reload           bool   `json:"reload"`
	InitializationID string `json:"initializationId,omitempty"`
}
type SkillsResult struct {
	Items        []SkillOutcome `json:"items"`
	ReloadStatus string         `json:"reloadStatus,omitempty"`
	Receipt      *SkillReceipt  `json:"receipt"`
}

// ValidateSkillsFrame includes a maximum-width RPC id and the trailing newline.
func ValidateSkillsFrame(req SkillsRequest) error {
	raw, err := json.Marshal(map[string]any{"id": int64(9223372036854775807), "method": "skills/apply", "params": req})
	if err != nil {
		return err
	}
	if len(raw)+1 >= 4*1024*1024 {
		return &LimitError{Resource: "IPC frame bytes", Actual: len(raw) + 1, Maximum: 4*1024*1024 - 1}
	}
	return nil
}
func (c *Application) inspectSkills(ctx context.Context, id string) (SkillsInspection, error) {
	var out SkillsInspection
	raw, err := c.skills.Call(ctx, id, "skills/inspect", map[string]any{})
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(raw, &out)
	return out, err
}
func (c *Application) applySkills(ctx context.Context, id string, req SkillsRequest) (SkillsResult, error) {
	var out SkillsResult
	if err := ValidateSkillsFrame(req); err != nil {
		return out, err
	}
	raw, err := c.skills.Call(ctx, id, "skills/apply", req)
	if err != nil {
		return out, err
	}
	if err = json.Unmarshal(raw, &out); err != nil {
		return out, err
	}
	return out, nil
}

func (c *Application) InstalledSkills(ctx context.Context, id string) ([]string, error) {
	facts, err := c.facts.GetContentFacts(ctx, id)
	if err != nil {
		return nil, err
	}
	if !facts.Running {
		return nil, fmt.Errorf("skills inventory requires running worker: %w", c.facts.InvalidState())
	}
	if c.skills == nil {
		return nil, fmt.Errorf("skills runtime unavailable: %w", apperr.ErrConflict)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := c.skills.Call(ctx, id, "skills/inventory", map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("read installed skills: %w", err)
	}
	var state struct {
		Skills []string `json:"skills"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, fmt.Errorf("decode installed skills: %w", err)
	}
	if state.Skills == nil {
		return nil, fmt.Errorf("worker did not confirm installed skills: %w", apperr.ErrConflict)
	}
	return state.Skills, nil
}
