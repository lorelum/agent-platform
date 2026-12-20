package usecase

import (
	"context"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
)

type CreateEnvironmentInput struct {
	Container            environment.Container
	ResidentAgents       []string
	CentralEnabled       bool
	OMPConfig            *agentconfig.AppliedOMPInput
	InitialSkills        *skills.SkillInitialization
	InitialInstructions  []instructions.ContainerInstruction
	GitHubConfigID       string
	LarkConfigID         string
	CatalogUpstreamAlias string
}

// AcceptanceStore commits each cross-domain acceptance as one SQLite transaction.
// No transaction handle escapes this port.
type AcceptanceStore interface {
	CreateContainerIdempotent(context.Context, *CreateEnvironmentInput, string, string, int) (environment.Container, bool, error)
	ReplayResidentUpdate(context.Context, string, ResidentUpdate) (environment.Container, bool, error)
	AcceptResidentUpdate(context.Context, string, ResidentUpdate, string) (environment.Container, bool, error)
	ActiveResidentRuns(context.Context, string) (int, error)
}
