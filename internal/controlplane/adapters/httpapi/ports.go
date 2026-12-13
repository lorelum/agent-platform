package httpapi

import (
	"context"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	taskenv "github.com/lorelum/agent-platform/internal/controlplane/execution/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/support/audit"
)

type Containers interface {
	ResourceOwner(context.Context, string, string) (string, error)
	GetContainer(ctx context.Context, id string) (environment.Container, error)
	ListContainersPageFiltered(ctx context.Context, filter environment.ContainerListFilter, pageToken string, pageSize int) (environment.ContainerPage, error)
	GetDesiredConfig(ctx context.Context, id string) (environment.DesiredConfig, int64, error)
}

type Combinations interface {
	GetResidentCandidate(ctx context.Context) (environment.ResidentCombination, error)
	SetResidentCandidate(context.Context, environment.ResidentCombination) error
}

type Catalog interface {
	CreateCatalogProfile(ctx context.Context, profile *agentconfig.CatalogProfile) error
	DeleteCatalogProfile(ctx context.Context, id string) error
	GetCatalogProfile(ctx context.Context, id string) (agentconfig.CatalogProfile, error)
	ListCatalogProfiles(ctx context.Context) ([]agentconfig.CatalogProfile, error)
	UpdateCatalogProfile(ctx context.Context, id string, profile *agentconfig.CatalogProfile) error
	LatestCatalogActivation(ctx context.Context, containerID string) (agentconfig.CatalogActivationRecord, bool, error)
	LatestCatalogActivationByOperation(ctx context.Context, containerID, operationID string) (agentconfig.CatalogActivationRecord, bool, error)
	LatestOMPActivation(ctx context.Context, containerID string) (agentconfig.CatalogActivationRecord, bool, error)
	LatestOMPActivationByOperation(ctx context.Context, containerID, operationID string) (agentconfig.CatalogActivationRecord, bool, error)
	GetAppliedOMPConfig(ctx context.Context, containerID string) (agentconfig.AppliedOMPConfig, bool, error)
}

type TaskAssets interface {
	CreateFrameworkImage(ctx context.Context, image *taskenv.FrameworkImage) error
	DeleteFrameworkImage(ctx context.Context, framework string) error
	GetFrameworkImage(ctx context.Context, framework string) (taskenv.FrameworkImage, error)
	ListFrameworkImages(ctx context.Context) ([]taskenv.FrameworkImage, error)
	UpdateFrameworkImage(ctx context.Context, framework string, image *taskenv.FrameworkImage) error
	GetEnvironment(ctx context.Context, name string) (taskenv.Environment, error)
	ListEnvironments(ctx context.Context) ([]taskenv.Environment, error)
	ListEnvironmentAdmissions(ctx context.Context, image string) ([]taskenv.EnvironmentAdmission, error)
}

type Skills interface {
	ListSkills(ctx context.Context) ([]skills.Skill, error)
	GetSkill(ctx context.Context, id string) (skills.Skill, error)
	DeleteSkill(ctx context.Context, id string) error
	ListSkillTemplates(ctx context.Context) ([]skills.SkillTemplate, error)
	SaveSkillTemplate(ctx context.Context, v skills.SkillTemplate, expected int64) (skills.SkillTemplate, error)
	DeleteSkillTemplate(ctx context.Context, id string) error
	GetContainerSkills(ctx context.Context, id string) (skills.ContainerSkills, error)
}

type Instructions interface {
	ListInstructions(ctx context.Context) ([]instructions.Instruction, error)
	GetInstruction(ctx context.Context, id string) (instructions.Instruction, error)
	DeleteInstruction(ctx context.Context, id string) error
	SaveInstruction(ctx context.Context, v instructions.Instruction) (instructions.Instruction, error)
	GetContainerInstruction(ctx context.Context, id, agent string) (instructions.ContainerInstruction, error)
}

type Connections interface {
	ContainerGitHubConfig(ctx context.Context, id string) (string, error)
}

type Audit interface {
	AppendAuditLog(ctx context.Context, entry *audit.AuditLog) error
}

type Health interface {
	Ping(ctx context.Context) error
}

// Repositories are the narrow reads and source operations used by HTTP routes.
type Repositories struct {
	Containers   Containers
	Combinations Combinations
	Catalog      Catalog
	TaskAssets   TaskAssets
	Skills       Skills
	Instructions Instructions
	Connections  Connections
	Audit        Audit
	Health       Health
}
