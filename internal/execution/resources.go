package execution

import "context"

// ExecutionObservation keeps client-go details inside the Kubernetes boundary.
type ExecutionObservation struct {
	UID, IP                                        string
	InputsWaiting, TaskStarted, Deadline, Deleting bool
	Termination                                    *Termination
}
type ExecutionSecret struct {
	UID string
	Key []byte
}

type ExecutionOperator interface {
	CreateExecutionSecret(context.Context, string, []byte, []byte) (string, error)
	CreateExecutionPod(context.Context, ExecutionPodSpec) (ExecutionObservation, error)
	ObserveExecution(context.Context, ExecutionPodSpec, string) (ExecutionObservation, error)
	ReadExecutionSecret(context.Context, string, string, string) (ExecutionSecret, error)
	DeleteExecutionPod(context.Context, string, string) error
	DeleteExecutionSecret(context.Context, string, string) error
	ListExecutionPods(context.Context) (map[string]string, error)
	ListExecutionSecrets(context.Context) (map[string]string, error)
}

// ExecutionPodSpec contains internal, already validated execution snapshots, not a manifest API.
type ExecutionPodSpec struct {
	ID, Name, SecretName                    string
	RuntimeImage, EnvironmentImage, CPImage string
	TokenSecretKey, CollectionSecretKey     string
	DeadlineSeconds                         int64
	WrapperArgs                             []string
	GatewayAPI, ModelID, DependencyMap      string
	CollectDirs, CollectExclude             []string
}
