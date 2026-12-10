package agentrun

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/customruntime"
)

// Profile is either an account's immutable definition revision, or an available
// official release (revision zero) which the account has not yet adopted.
type Profile struct {
	ProfileSummary
	SystemInstructions string `json:"systemInstructions"`
}

type ProfileSummary struct {
	ID               string               `json:"id"`
	Name             string               `json:"name"`
	Source           string               `json:"source"`
	Revision         int64                `json:"revision"`
	Model            string               `json:"model"`
	ThinkingLevel    ProfileThinkingLevel `json:"thinkingLevel,omitempty"`
	WorkerCount      int                  `json:"workerCount"`
	OfficialVersion  string               `json:"officialVersion,omitempty"`
	AvailableVersion string               `json:"availableVersion,omitempty"`
	ContentID        string               `json:"contentId,omitempty"`
}

const dailyReportID = "ap-daily-report"

func IsOfficialProfileID(id string) bool { return id == dailyReportID }

func DailyReportProfile() Profile {
	return Profile{
		ProfileSummary:     ProfileSummary{ID: dailyReportID, Name: "官方日报", Source: "official", AvailableVersion: "1", Model: "openai/gpt-6.1-terra"},
		SystemInstructions: "根据本轮提供的事实生成中文日报，列出已完成事项、风险和后续行动。不得编造数据；资料不足时明确指出。调用 save_report 保存 Markdown 原件，并在回复中给出报告摘要。",
	}
}

type ProfileContent struct {
	Name               string               `json:"name"`
	Model              string               `json:"model"`
	ThinkingLevel      ProfileThinkingLevel `json:"thinkingLevel,omitempty"`
	SystemInstructions string               `json:"systemInstructions"`
}

// Omission selects the SDK default; an explicit JSON null or empty string is not a level.
type ProfileThinkingLevel string

func (level *ProfileThinkingLevel) UnmarshalJSON(b []byte) error {
	var value string
	if err := json.Unmarshal(b, &value); err != nil || value == "" {
		return fmt.Errorf("thinkingLevel must be a nonempty string: %w", apperr.ErrInvalid)
	}
	*level = ProfileThinkingLevel(value)
	return nil
}

func (p ProfileContent) Definition(id string) (Definition, error) {
	d := Definition{Model: p.Model, ThinkingLevel: string(p.ThinkingLevel), SystemInstructions: p.SystemInstructions, Tools: []string{}, RuntimeVersion: customruntime.Version}
	if strings.TrimSpace(p.Name) == "" || len(p.Name) > 256 {
		return Definition{}, fmt.Errorf("profile name must be 1–256 bytes: %w", apperr.ErrInvalid)
	}
	return d, d.Validate(id)
}

type Assignment struct {
	WorkerID   string `json:"workerId"`
	WorkerName string `json:"workerName"`
	ProfileID  string `json:"profileId"`
	Name       string `json:"name"`
	Source     string `json:"source"`
	Revision   int64  `json:"revision"`
}

type ProfileDeletionImpact struct {
	Revision     int64        `json:"revision"`
	Workers      []Assignment `json:"workers"`
	EventRuleIDs []string     `json:"eventRuleIds"`
	ScheduleIDs  []string     `json:"scheduleIds"`
	ActiveRunIDs []string     `json:"activeRunIds"`
}

// ProfileStore is the account-scoped management surface, separate from dispatch.
type ProfileStore interface {
	ListProfiles(ctx context.Context, owner, source string) ([]ProfileSummary, error)
	GetProfile(ctx context.Context, owner, id string, revision int64) (Profile, error)
	ProfileVersions(ctx context.Context, owner, id string) ([]Profile, error)
	CreateProfile(ctx context.Context, owner, id, preset string, content ProfileContent) (Profile, error)
	PublishProfile(ctx context.Context, owner, id string, base int64, content ProfileContent) (Profile, error)
	AdoptProfile(ctx context.Context, owner, id, officialVersion string, base int64) (Profile, error)
	ProfileDeletionImpact(ctx context.Context, owner, id string) (ProfileDeletionImpact, error)
	DeleteProfile(ctx context.Context, owner, id string, base int64) error
	ProfileAssignments(ctx context.Context, owner, worker, profile string) ([]Assignment, error)
	SetProfileAssignment(ctx context.Context, owner, worker, profile string, assigned bool) error
	RuntimeEnabled(ctx context.Context, owner, worker string) (bool, error)
}

func (s *Service) ProfileStore() (ProfileStore, error) {
	if s != nil {
		if store, ok := s.store.(ProfileStore); ok {
			return store, nil
		}
	}
	return nil, ErrUnavailable
}

type CustomRuntimeState struct {
	Enabled         bool   `json:"enabled"`
	State           string `json:"state"`
	ObservedVersion string `json:"observedVersion,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

// ObserveCustomRuntime never infers a Pod's version from desired enablement.
func (s *Service) ObserveCustomRuntime(ctx context.Context, scope Scope, enabled bool) (CustomRuntimeState, RunCapabilities) {
	if !enabled {
		return CustomRuntimeState{State: "disabled", Reason: "Worker 未启用 AP Custom"}, RunCapabilities{}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	caps, err := s.ConversationCapabilities(ctx, scope)
	state := CustomRuntimeState{Enabled: true}
	switch {
	case err != nil:
		state.State, state.Reason = "waiting_for_worker", "尚未获得当前 Worker 的已认证运行时证据"
	case caps.CustomRuntimeVersion != customruntime.Version:
		state.State, state.Reason = "incompatible", "当前 Worker 未报告匹配的 AP Custom 版本"
		state.ObservedVersion = caps.CustomRuntimeVersion
	default:
		state.State, state.ObservedVersion = "ready", caps.CustomRuntimeVersion
	}
	return state, caps
}

func (state CustomRuntimeState) Catalog(caps RunCapabilities) customruntime.ResourceCatalog {
	catalog := customruntime.Catalog()
	for i := range catalog.Capabilities {
		c := &catalog.Capabilities[i]
		switch {
		case state.State != "ready":
			c.Status, c.Reason = "unconfirmed", state.Reason
		case c.Kind != "mcp":
			c.Status, c.Reason = "installed", "Worker 已报告匹配的运行时版本；未验证调用结果"
		case !caps.CustomMCPConfigured:
			c.Status, c.Reason = "unconfigured", "Worker 未确认 MCP 配置引用"
		default:
			c.Status, c.Reason = "configured", "Worker 已解析配置引用；未验证外部服务连通性或调用结果"
		}
	}
	return catalog
}
