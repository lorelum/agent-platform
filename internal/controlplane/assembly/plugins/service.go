package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

type Source struct {
	Name              string    `json:"name"`
	Source            string    `json:"source"`
	Path              string    `json:"path,omitempty"`
	ConfiguredPlugins *[]string `json:"configuredPlugins,omitempty"`
}
type Plugin struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Source      string `json:"source"`
	Path        string `json:"path,omitempty"`
	Marketplace string `json:"marketplace,omitempty"`
	Version     string `json:"version,omitempty"`
	Enabled     *bool  `json:"enabled,omitempty"`
	Scope       string `json:"scope"`
	Origin      string `json:"origin"`
	Recovery    string `json:"recovery"`
}
type PublicSelection struct {
	VersionID string `json:"versionId"`
	Version   int    `json:"version"`
	Status    string `json:"status"`
}
type Hook struct {
	Key          string `json:"key"`
	PluginID     string `json:"pluginId"`
	Source       string `json:"source"`
	SourcePath   string `json:"sourcePath"`
	EventName    string `json:"eventName"`
	Command      string `json:"command,omitempty"`
	CurrentHash  string `json:"currentHash,omitempty"`
	TrustStatus  string `json:"trustStatus"`
	Enabled      *bool  `json:"enabled,omitempty"`
	IsManaged    bool   `json:"isManaged,omitempty"`
	DisplayOrder int    `json:"displayOrder,omitempty"`
	Registration string `json:"registration"`
	Execution    string `json:"execution"`
}
type Inventory struct {
	Agent            string                     `json:"agent"`
	Scope            string                     `json:"scope"`
	Sources          []Source                   `json:"sources"`
	Plugins          []Plugin                   `json:"plugins"`
	Hooks            []Hook                     `json:"hooks"`
	Busy             bool                       `json:"busy"`
	HookDiscovery    string                     `json:"hookDiscovery"`
	Reason           string                     `json:"reason,omitempty"`
	PublicSelections map[string]PublicSelection `json:"publicSelections,omitempty"`
}
type Request struct {
	Action      string `json:"action"`
	Target      string `json:"target,omitempty"`
	Key         string `json:"key,omitempty"`
	CurrentHash string `json:"currentHash,omitempty"`
	Confirmed   bool   `json:"confirmed"`
	PackageSpec string `json:"-"`
}
type ReviewRequest struct {
	Key         string `json:"key"`
	CurrentHash string `json:"currentHash"`
}
type ReviewFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}
type Review struct {
	Key             string       `json:"key"`
	CurrentHash     string       `json:"currentHash"`
	PluginID        string       `json:"pluginId"`
	SourcePath      string       `json:"sourcePath"`
	Command         string       `json:"command,omitempty"`
	Files           []ReviewFile `json:"files"`
	ContentComplete bool         `json:"contentComplete"`
}
type Result struct {
	Status      string `json:"status"`
	Native      string `json:"native"`
	Persistence string `json:"persistence"`
	Reason      string `json:"reason,omitempty"`
	Effect      string `json:"effect"`
}
type Runtime interface {
	Call(context.Context, string, string, any) (json.RawMessage, error)
}
type Environment interface {
	WaitLock(context.Context, string) (func(), error)
	MCPFacts(context.Context, string) (mcp.Facts, error)
}
type Service struct {
	runtime     Runtime
	environment Environment
	store       LibraryStore
	fetch       Fetcher
}

func New(runtime Runtime, environment Environment) *Service {
	return &Service{runtime: runtime, environment: environment}
}

var ErrRuntimeUpdateRequired = fmt.Errorf("Plugin install requires an explicit worker runtime update: %w", apperr.ErrConflict)

func invalid() error { return fmt.Errorf("invalid native plugin request: %w", apperr.ErrInvalid) }
func text(value string) bool {
	return strings.TrimSpace(value) != "" && len(value) <= 4096 && !strings.ContainsAny(value, "\x00\r\n")
}
func validate(agent string, req Request) error {
	if agent != "codex" && agent != "omp" {
		return invalid()
	}
	switch req.Action {
	case "trust", "untrust", "enable", "disable":
		if agent != "codex" || !req.Confirmed || !text(req.Key) || !text(req.CurrentHash) || req.Target != "" {
			return invalid()
		}
	case "uninstall", "plugin-enable", "plugin-disable", "update", "update-marketplace":
		if (req.Action == "update" && agent != "omp") || (req.Action == "update-marketplace" && agent != "codex") {
			return invalid()
		}
		if !req.Confirmed || !text(req.Target) || req.Key != "" || req.CurrentHash != "" {
			return invalid()
		}
	default:
		return invalid()
	}
	return nil
}
func (s *Service) ready(ctx context.Context, id, agent string, extendedInstall bool) error {
	if agent != "codex" && agent != "omp" {
		return invalid()
	}
	facts, err := s.environment.MCPFacts(ctx, id)
	if err != nil {
		return err
	}
	if !facts.Running || !facts.Agents[agent] {
		return fmt.Errorf("native plugin target must be running with agent installed: %w", apperr.ErrConflict)
	}
	if extendedInstall && !facts.ExtendedPluginInstall {
		return ErrRuntimeUpdateRequired
	}
	if s.runtime == nil {
		return fmt.Errorf("native plugin runtime unavailable: %w", apperr.ErrConflict)
	}
	return nil
}
func (s *Service) List(ctx context.Context, id, agent string) (Inventory, error) {
	if err := s.ready(ctx, id, agent, false); err != nil {
		return Inventory{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	raw, err := s.runtime.Call(ctx, id, "plugins/list", map[string]string{"agent": agent})
	var out Inventory
	if err != nil || json.Unmarshal(raw, &out) != nil || out.Agent != agent || out.Scope != "user" || out.Sources == nil || out.Plugins == nil || out.Hooks == nil || (out.HookDiscovery != "succeeded" && out.HookDiscovery != "unknown") {
		return Inventory{}, fmt.Errorf("native plugin inventory unavailable: %w", apperr.ErrConflict)
	}
	// Selection evidence comes only from the control plane, not the native worker.
	out.PublicSelections = nil
	if s.store != nil && len(out.Plugins) != 0 {
		selections, err := s.store.PublicPluginSelections(ctx, id, agent)
		if err != nil {
			return Inventory{}, err
		}
		for _, plugin := range out.Plugins {
			if selection, ok := selections[plugin.ID]; ok {
				if out.PublicSelections == nil {
					out.PublicSelections = make(map[string]PublicSelection)
				}
				out.PublicSelections[plugin.ID] = selection
			}
		}
	}
	return out, nil
}
func (s *Service) Review(ctx context.Context, id, agent string, req ReviewRequest) (Review, error) {
	if agent != "codex" || !text(req.Key) || !text(req.CurrentHash) {
		return Review{}, invalid()
	}
	if err := s.ready(ctx, id, agent, false); err != nil {
		return Review{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	raw, err := s.runtime.Call(ctx, id, "plugins/review", struct {
		Agent string `json:"agent"`
		ReviewRequest
	}{agent, req})
	var out Review
	if err != nil || json.Unmarshal(raw, &out) != nil || out.Key != req.Key || out.CurrentHash != req.CurrentHash || out.Files == nil {
		return Review{}, fmt.Errorf("native hook review unavailable or changed: %w", apperr.ErrConflict)
	}
	return out, nil
}
func unknown() Result {
	return Result{Status: "unknown", Native: "unknown", Persistence: "unknown", Reason: "native plugin outcome unknown; inspect before another operation", Effect: "new-session"}
}
func (s *Service) Apply(ctx context.Context, id, agent string, req Request) (Result, error) {
	if err := validate(agent, req); err != nil {
		return Result{}, err
	}
	return s.apply(ctx, id, agent, req, "", "", "", nil)
}
func (s *Service) apply(ctx context.Context, id, agent string, req Request, marketplace, marketplaceName, sourceID string, runtimeRevision *int64) (out Result, retErr error) {
	unlock, err := s.environment.WaitLock(ctx, id)
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	public := strings.HasPrefix(sourceID, "public-")
	extendedInstall := public || req.PackageSpec != "" || (marketplace != "" && !legacyGitMarketplace(marketplace))
	if err := s.ready(ctx, id, agent, extendedInstall); err != nil {
		return Result{}, err
	}
	if public {
		if runtimeRevision == nil {
			return Result{}, apperr.ErrConfirmationExpired
		}
		if err := s.store.AcceptPublicPlugin(ctx, id, agent, req.Target, sourceID, *runtimeRevision); err != nil {
			return Result{}, err
		}
		defer func() {
			writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if out.Effect == "" {
				out = unknown()
			}
			if err := s.store.SetPublicPluginResult(writeCtx, id, agent, req.Target, sourceID, out); err != nil {
				retErr = fmt.Errorf("save accepted plugin outcome: %w", err)
			}
		}()
	}
	// Once dispatched, browser disconnects must not cancel native writes. The
	// resident runtime owns its writer until work actually ends, even on timeout.
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 260*time.Second)
	defer cancel()
	raw, err := s.runtime.Call(callCtx, id, "plugins/apply", struct {
		Agent string `json:"agent"`
		Request
		Marketplace       string `json:"marketplace,omitempty"`
		MarketplaceName   string `json:"marketplaceName,omitempty"`
		PackageSpec       string `json:"packageSpec,omitempty"`
		ReplaceDefinition bool   `json:"replaceDefinition,omitempty"`
	}{agent, req, marketplace, marketplaceName, req.PackageSpec, public})
	if err != nil || json.Unmarshal(raw, &out) != nil || out.Effect != "new-session" {
		return unknown(), nil
	}
	switch {
	case out.Status == "completed" && out.Native == "succeeded" && out.Persistence == "succeeded":
	case out.Status == "partial" && out.Native == "succeeded" && out.Persistence == "unknown":
	case out.Status == "failed" && out.Native == "failed" && out.Persistence == "unknown":
	case out.Status == "unknown" && out.Native == "unknown" && out.Persistence == "unknown":
	default:
		return unknown(), nil
	}
	// Preserve only fixed runtime reason codes, never native error text.
	if out.Status == "completed" {
		out.Reason = ""
	} else {
		switch out.Reason {
		case "native-operation-unconfirmed", "ordinary-state-persistence-unconfirmed",
			"invalid-native-plugin-source", "invalid-native-plugin-selector",
			"invalid-plugin-target", "native-plugin-not-installed", "native-hook-review-stale",
			"invalid-native-hook-request", "native-config-unconfirmed", "native-writer-busy", "native-state-role-unavailable", "native-plugin-source-conflict", "native-hook-trust-required", "native-plugin-already-installed", "native-marketplace-not-configured":
		default:
			out.Reason = "native plugin operation " + out.Status
		}
	}
	if !public && s.store != nil && out.Native == "succeeded" && (req.Action == "install" || req.Action == "uninstall") {
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := s.store.ClearPublicPluginSelection(writeCtx, id, agent, req.Target); err != nil {
			return out, fmt.Errorf("clear accepted plugin selection: %w", err)
		}
	}
	return out, nil
}
