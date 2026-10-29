package resident

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lorelum/agent-platform/internal/skillhub"
	"github.com/lorelum/agent-platform/internal/storage"
	"github.com/lorelum/agent-platform/internal/workerops"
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
	Package          string   `json:"package"`
	Digest           string   `json:"digest"`
	Remove           []string `json:"remove"`
	Reload           bool     `json:"reload"`
	InitializationID string   `json:"initializationId,omitempty"`
}
type SkillsResult struct {
	Items   []storage.SkillOutcome `json:"items"`
	Native  json.RawMessage        `json:"native"`
	Receipt *SkillReceipt          `json:"receipt"`
}

// ValidateSkillsFrame uses a maximum-width RPC id, leaving the public frame contract unchanged.
func ValidateSkillsFrame(req SkillsRequest) error {
	raw, err := json.Marshal(map[string]any{"id": int64(9223372036854775807), "method": "skills/apply", "params": req})
	if err != nil {
		return err
	}
	if len(raw)+1 >= workerops.MaxFrameBytes {
		return fmt.Errorf("skills request exceeds IPC frame: %w", skillhub.ErrLimit)
	}
	return nil
}
func (c *Creator) inspectSkills(ctx context.Context, id string) (SkillsInspection, error) {
	var out SkillsInspection
	raw, err := c.skills.Call(ctx, id, "skills/inspect", map[string]any{})
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(raw, &out)
	return out, err
}
func (c *Creator) applySkills(ctx context.Context, id string, req SkillsRequest) (SkillsResult, error) {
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
