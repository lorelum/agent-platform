package controlplane

import (
	"context"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/assembly/skills"
	"github.com/lorelum/agent-platform/internal/environment"
)

type RegisterEnvironmentInput struct {
	Container environment.Container
	OMPConfig *agentconfig.AppliedOMPInput
}

type CreateEnvironmentInput struct {
	Container           environment.Container
	ResidentAgents      []string
	OMPConfig           *agentconfig.AppliedOMPInput
	InitialSkills       *skills.SkillInitialization
	InitialInstructions []instructions.ContainerInstruction
	GitHubConfigID      string
}

// AcceptanceStore commits each cross-domain acceptance as one SQLite transaction.
// No transaction handle escapes this port.
type AcceptanceStore interface {
	CreateContainer(context.Context, *RegisterEnvironmentInput) error
	CreateContainerIdempotent(context.Context, *CreateEnvironmentInput, string, string, int) (environment.Container, bool, error)
	ReplayResidentUpdate(context.Context, string, string, int64, bool, string) (environment.Container, bool, error)
	AcceptResidentUpdate(context.Context, string, string, int64, bool, *agentconfig.AppliedOMPInput) (environment.Container, bool, error)
	SelectGitHubConfig(context.Context, string, string, int64) error
	AcceptInstruction(context.Context, string, instructions.ContainerInstruction, int64) error
	DeleteFrameworkImage(context.Context, string) error
}
