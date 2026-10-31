package skills

import (
	"context"
	"time"
)

const writeTimeout = 10 * time.Second

type ApplicationRepository interface {
	Repository
	GetContainerSkills(context.Context, string) (ContainerSkills, error)
	AcceptContainerSkills(context.Context, string, int64, int64, SkillSnapshot, ContainerSkills) error
	SetContainerSkills(context.Context, string, ContainerSkills, int64) error
}
type ContentFacts struct {
	Running         bool
	DesiredRevision int64
	SharedContent   bool
	ContentPending  bool
	Valid           bool
}
type EnvironmentFacts interface {
	GetContentFacts(context.Context, string) (ContentFacts, error)
	InvalidState() error
}
type OperationLocks interface {
	WaitLock(context.Context, string) (func(), error)
}
