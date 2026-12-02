package codex

import (
	"context"
	"maps"
	"slices"
	"time"
)

const centralCatalogItemTimeout = 30 * time.Second

// CentralCatalogAgent is the portion of a Paseo agent snapshot needed to select safe refresh targets.
type CentralCatalogAgent struct {
	ID                 string            `json:"id"`
	Provider           string            `json:"provider"`
	CWD                string            `json:"cwd"`
	WorkspaceID        string            `json:"workspaceId"`
	Status             string            `json:"status"`
	ArchivedAt         string            `json:"archivedAt"`
	Internal           bool              `json:"internal"`
	Background         bool              `json:"background"`
	Labels             map[string]string `json:"labels"`
	ActiveTurn         *struct{}         `json:"activeTurn"`
	PendingPermissions []struct{}        `json:"pendingPermissions"`
	AttentionReason    string            `json:"attentionReason"`
	Persistence        *struct {
		Provider  string `json:"provider"`
		SessionID string `json:"sessionId"`
	} `json:"persistence"`
}

func (a CentralCatalogAgent) topLevelCodex() bool {
	_, child := a.Labels["paseo.parent-agent-id"]
	return a.Provider == Framework && !a.Internal && !a.Background && !child
}

func (a CentralCatalogAgent) skipReason() string {
	switch {
	case a.ArchivedAt != "":
		return "archived"
	case a.Status == "running" || a.ActiveTurn != nil || len(a.PendingPermissions) != 0 || a.AttentionReason == "permission":
		return "busy-or-pending-work"
	case a.Status != "idle" || a.PendingPermissions == nil || a.WorkspaceID == "" || a.Persistence == nil || a.Persistence.Provider != Framework || a.Persistence.SessionID == "":
		return "runtime-ineligible"
	}
	return ""
}

func (a CentralCatalogAgent) sameScope(b CentralCatalogAgent) bool {
	return a.ID == b.ID && a.CWD == b.CWD && a.WorkspaceID == b.WorkspaceID
}

// CentralCatalogSession is one authenticated connection to a confirmed logical Host.
type CentralCatalogSession interface {
	FetchAgents(ctx context.Context, cursor string) (agents []CentralCatalogAgent, nextCursor string, outcome ActivationOutcome)
	FetchAgent(ctx context.Context, id string) (*CentralCatalogAgent, ActivationOutcome)
	RefreshDirectory(ctx context.Context, cwd string) ActivationOutcome
	ListModels(ctx context.Context, cwd string) ([]string, ActivationOutcome)
	RefreshAgent(ctx context.Context, id string) ActivationOutcome
}

// ActivateCentralCatalog uses directory evidence separately from session refresh
// acknowledgements. It neither resumes inactive sessions nor retries mutations.
func ActivateCentralCatalog(ctx context.Context, client CentralCatalogSession, modelIDs []string, current func(context.Context) bool, result *CatalogActivation) {
	initial, outcome := centralCatalogTargets(ctx, client)
	result.Discovery = outcome
	if outcome.Status != "succeeded" {
		return
	}
	directories := map[string]bool{"/workspace": false}
	for _, id := range slices.Sorted(maps.Keys(initial)) {
		a := initial[id]
		if a.ArchivedAt == "" {
			directories[a.CWD] = false
		}
		reason := a.skipReason()
		if reason == "" {
			reason = "not-attempted"
		}
		result.Sessions = append(result.Sessions, SessionActivation{AgentID: id, CWD: a.CWD, ActivationOutcome: ActivationOutcome{Status: "skipped", Reason: reason}})
	}
	generationUnknown := ActivationOutcome{Status: "unknown", Reason: "worker-generation-unconfirmed"}
	for _, cwd := range slices.Sorted(maps.Keys(directories)) {
		if !current(ctx) {
			result.Discovery = generationUnknown
			return
		}
		outcome := confirmCentralDirectory(ctx, client, cwd, modelIDs)
		if !current(ctx) {
			outcome = generationUnknown
		}
		result.Directories = append(result.Directories, DirectoryActivation{CWD: cwd, ActivationOutcome: outcome})
		if outcome == generationUnknown {
			return
		}
		directories[cwd] = outcome.Status == "succeeded"
	}

	recheck := false
	for i := range result.Sessions {
		s := &result.Sessions[i]
		if s.Reason == "not-attempted" {
			if directories[s.CWD] {
				recheck = true
			} else {
				s.Reason = "directory-unconfirmed"
			}
		}
	}
	if !recheck {
		return
	}
	visible, outcome := centralCatalogTargets(ctx, client)
	if outcome.Status != "succeeded" {
		result.Discovery = outcome
		return
	}
	for i := range result.Sessions {
		s := &result.Sessions[i]
		if s.Reason != "not-attempted" {
			continue
		}
		original := initial[s.AgentID]
		if reason := centralScopeChange(original, visible[s.AgentID]); reason != "" {
			s.Reason = reason
			continue
		}
		s.ActivationOutcome = refreshCentralAgent(ctx, client, original, current, generationUnknown)
		if s.ActivationOutcome == generationUnknown {
			return
		}
	}
}

func centralCatalogTargets(ctx context.Context, client CentralCatalogSession) (map[string]CentralCatalogAgent, ActivationOutcome) {
	agents := make(map[string]CentralCatalogAgent)
	cursors := make(map[string]bool)
	for cursor := ""; ; {
		page, next, outcome := client.FetchAgents(ctx, cursor)
		if outcome.Status != "succeeded" {
			return nil, outcome
		}
		for _, agent := range page {
			if agent.topLevelCodex() {
				agents[agent.ID] = agent
			} else {
				delete(agents, agent.ID)
			}
		}
		if next == "" {
			return agents, outcome
		}
		if cursors[next] {
			return nil, ActivationOutcome{Status: "failed", Reason: "incomplete-agent-directory"}
		}
		cursors[next] = true
		cursor = next
	}
}

func confirmCentralDirectory(ctx context.Context, client CentralCatalogSession, cwd string, modelIDs []string) ActivationOutcome {
	ctx, cancel := context.WithTimeout(ctx, centralCatalogItemTimeout)
	defer cancel()
	if outcome := client.RefreshDirectory(ctx, cwd); outcome.Status != "succeeded" {
		return outcome
	}
	models, outcome := client.ListModels(ctx, cwd)
	if outcome.Status != "succeeded" {
		return outcome
	}
	visible := make(map[string]bool, len(models))
	for _, id := range models {
		visible[id] = true
	}
	for _, id := range modelIDs {
		if !visible[id] {
			return ActivationOutcome{Status: "failed", Reason: "models-not-visible"}
		}
	}
	return outcome
}

func centralScopeChange(original, latest CentralCatalogAgent) string {
	if !original.sameScope(latest) || !latest.topLevelCodex() {
		return "scope-changed-or-no-longer-visible"
	}
	if reason := latest.skipReason(); reason != "" {
		return reason
	}
	if latest.Persistence.SessionID != original.Persistence.SessionID {
		return "scope-changed-or-no-longer-visible"
	}
	return ""
}

func refreshCentralAgent(ctx context.Context, client CentralCatalogSession, original CentralCatalogAgent, current func(context.Context) bool, generationUnknown ActivationOutcome) ActivationOutcome {
	item, cancel := context.WithTimeout(ctx, centralCatalogItemTimeout)
	defer cancel()
	latest, outcome := client.FetchAgent(item, original.ID)
	if outcome.Status != "succeeded" {
		return outcome
	}
	if latest == nil {
		return ActivationOutcome{Status: "skipped", Reason: "scope-changed-or-no-longer-visible"}
	}
	if reason := centralScopeChange(original, *latest); reason != "" {
		return ActivationOutcome{Status: "skipped", Reason: reason}
	}
	if !current(ctx) {
		return generationUnknown
	}
	outcome = client.RefreshAgent(item, original.ID)
	if !current(ctx) {
		return generationUnknown
	}
	return outcome
}
