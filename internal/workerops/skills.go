package workerops

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lorelum/agent-platform/internal/storage"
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
	if len(raw)+1 >= maxFrameBytes {
		return fmt.Errorf("skills request exceeds IPC frame: %w", storage.ErrLimit)
	}
	return nil
}
func (m *Manager) InspectSkills(ctx context.Context, id string) (SkillsInspection, error) {
	var out SkillsInspection
	raw, err := m.Call(ctx, id, "skills/inspect", map[string]any{})
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(raw, &out)
	return out, err
}
func (m *Manager) ApplySkills(ctx context.Context, id string, req SkillsRequest) (SkillsResult, error) {
	var out SkillsResult
	if err := ValidateSkillsFrame(req); err != nil {
		return out, err
	}
	raw, err := m.Call(ctx, id, "skills/apply", req)
	if err != nil {
		return out, err
	}
	if err = json.Unmarshal(raw, &out); err != nil {
		return out, err
	}
	expected := map[string]string{}
	for _, directory := range req.Remove {
		expected[directory] = "remove"
	}
	// Replacement names are checked by resident against its immutable snapshot.
	for _, item := range out.Items {
		if item.Status != "succeeded" && item.Status != "failed" && item.Status != "unknown" {
			return SkillsResult{}, fmt.Errorf("invalid skills outcome")
		}
		if item.Action == "remove" && expected[item.Directory] != "remove" {
			return SkillsResult{}, fmt.Errorf("unexpected skills removal")
		}
	}
	return out, nil
}
