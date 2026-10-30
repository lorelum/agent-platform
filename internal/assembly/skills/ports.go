package skills

import (
	"context"
	"log/slog"
	"time"
)

const writeTimeout = 10 * time.Second

type ApplicationRepository interface {
	Repository
	GetContainerSkills(context.Context, string) (ContainerSkills, error)
	AcceptContainerSkills(context.Context, string, int64, SkillSnapshot, ContainerSkills) error
	SetContainerSkills(context.Context, string, ContainerSkills, int64) error
}
type ContentFacts struct {
	Running         bool
	DesiredRevision int64
	SharedContent   bool
	ContentPending  bool
	Valid           bool
	Agents          map[string]bool
}
type EnvironmentFacts interface {
	GetContentFacts(context.Context, string) (ContentFacts, error)
	InvalidState() error
}
type OperationLocks interface{ TryLock(string) (func(), bool) }
type Application struct {
	store  ApplicationRepository
	skills SkillsRuntime
	facts  EnvironmentFacts
	locks  OperationLocks
	logger *slog.Logger
}

func NewApplication(repo ApplicationRepository, runtime SkillsRuntime, facts EnvironmentFacts, locks OperationLocks, logger *slog.Logger) *Application {
	if logger == nil {
		logger = slog.Default()
	}
	return &Application{store: repo, skills: runtime, facts: facts, locks: locks, logger: logger}
}
