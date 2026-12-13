package service

import (
	"context"

	"github.com/lorelum/agent-platform/internal/controlplane/execution"
)

// Repository persists execution acceptance, immutable termination and file accounting.
// AcceptExecution serializes the authoritative capacity check and insert in one
// immediate write transaction; a preflight check alone never authorizes acceptance.
type Repository interface {
	CheckExecutionAdmission(context.Context, int64, execution.ExecutionAdmission) error
	AcceptExecution(context.Context, execution.Execution, execution.ExecutionAdmission) (execution.Execution, bool, error)
	FindExecutionByKey(context.Context, string, string) (execution.Execution, error)
	GetExecution(context.Context, string, string) (execution.Execution, error)
	ExecutionByID(context.Context, string) (execution.Execution, error)
	RequestExecutionCancel(context.Context, string, string, string) (execution.Execution, error)
	TerminateExecution(context.Context, string, execution.Termination, string) (execution.Execution, bool, error)
	SetExecutionArtifact(context.Context, string, int64, string) error
	FailExecutionArtifact(context.Context, string, string) error
	FinalizeUncollectedArtifacts(context.Context, string) (int64, error)
	ListExecutionsPastArtifactRetention(context.Context, string) ([]execution.ExecutionFiles, error)
	MarkExecutionFilesRemoved(context.Context, string) error
	DeleteExecutionsPastRecordRetention(context.Context, string) (int64, error)
	ExecutionFileRefs(context.Context, string) (bool, bool, error)
	ListExecutionWork(context.Context) ([]execution.Execution, error)
	SetExecutionResourceUIDs(context.Context, string, string, string) error
	SetExecutionResourcesCleaned(context.Context, string, bool) error
	MarkExecutionRunning(context.Context, string) error
	BeginExecutionCreation(context.Context, string, string, string) error
}
