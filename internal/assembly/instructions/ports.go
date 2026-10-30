package instructions

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"
)

const writeTimeout = 10 * time.Second

type ApplicationRepository interface {
	GetInstruction(context.Context, string) (Instruction, error)
	GetContainerInstruction(context.Context, string, string) (ContainerInstruction, error)
	AcceptInstruction(context.Context, string, ContainerInstruction, int64) error
	SetContainerInstruction(context.Context, string, ContainerInstruction) error
}
type Runtime interface {
	Call(context.Context, string, string, any) (json.RawMessage, error)
}
type ContentFacts struct {
	Running         bool
	DesiredRevision int64
	Valid           bool
	Agents          map[string]bool
}
type EnvironmentFacts interface {
	GetInstructionFacts(context.Context, string) (ContentFacts, error)
	InvalidState() error
}
type OperationLocks interface{ TryLock(string) (func(), bool) }
type Application struct {
	store  ApplicationRepository
	skills Runtime
	facts  EnvironmentFacts
	locks  OperationLocks
	logger *slog.Logger
}

func NewApplication(repo ApplicationRepository, runtime Runtime, facts EnvironmentFacts, locks OperationLocks, logger *slog.Logger) *Application {
	if logger == nil {
		logger = slog.Default()
	}
	return &Application{store: repo, skills: runtime, facts: facts, locks: locks, logger: logger}
}
