package controlplane

import (
	"context"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/assembly/skills"
	"github.com/lorelum/agent-platform/internal/environment"
)

type CreateEnvironmentInput struct {
	Container            environment.Container
	ResidentAgents       []string
	OMPConfig            *agentconfig.AppliedOMPInput
	InitialSkills        *skills.SkillInitialization
	InitialInstructions  []instructions.ContainerInstruction
	InitialMCP           *mcp.State
	GitHubConfigID       string
	LarkConfigID         string
	CatalogUpstreamAlias string
}

// AcceptanceStore commits each cross-domain acceptance as one SQLite transaction.
// No transaction handle escapes this port.
type AcceptanceStore interface {
	CreateContainerIdempotent(context.Context, *CreateEnvironmentInput, string, string, int) (environment.Container, bool, error)
	ReplayResidentUpdate(context.Context, string, string, int64, bool, string, environment.ResidentCombination) (environment.Container, bool, error)
	AcceptResidentUpdate(context.Context, string, string, int64, bool, *agentconfig.AppliedOMPInput, environment.ResidentCombination) (environment.Container, bool, error)
}
