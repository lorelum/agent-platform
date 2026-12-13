package instructions

import (
	"context"
	"encoding/json"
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
type OperationLocks interface {
	WaitLock(context.Context, string) (func(), error)
}
