package skills

import (
	"context"
	"encoding/json"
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
	Items   []SkillOutcome  `json:"items"`
	Native  json.RawMessage `json:"native"`
	Receipt *SkillReceipt   `json:"receipt"`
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
