package execution

import (
	"errors"
	"fmt"
	taskenv "github.com/lorelum/agent-platform/internal/controlplane/execution/environment"
	"time"
)

const (
	ExecutionAccepted   = "accepted"
	ExecutionRunning    = "running"
	ExecutionTerminated = "terminated"

	ArtifactAvailable   = "available"
	ArtifactUnavailable = "unavailable"
	ArtifactExpired     = "expired"

	// ArtifactNotCollected 是尚未得出收集结论时的 reason；它同时决定产物预留何时释放。
	ArtifactNotCollected = "not_collected"
)

type Termination struct {
	At       string `json:"at"`
	Source   string `json:"source"` // kubelet | wrapper | cp
	Reason   string `json:"reason"`
	ExitCode *int   `json:"exitCode,omitempty"`
	Signal   string `json:"signal,omitempty"`
	OOM      bool   `json:"oomKilled"`
}

type ArtifactStatus struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	Bytes  int64  `json:"bytes,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

func FormatTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

var (
	// ErrIdempotencyConflict 同一调用方的幂等键已绑定不同内容。
	ErrIdempotencyConflict = errors.New("storage: idempotency key reused with different request")
	// ErrConcurrencyFull 非终态 execution 数已达上限。
	ErrConcurrencyFull = errors.New("storage: execution concurrency limit reached")
	// ErrStorageFull 已存数据加预留超出产物存储容量。
	ErrStorageFull = errors.New("storage: execution storage capacity exceeded")
)

type ExecutionCall struct {
	Protocol       string   `json:"protocol"`
	Model          string   `json:"model"`
	PromptFile     string   `json:"promptFile"`
	TimeoutSeconds int      `json:"timeoutSeconds"`
	PiArgs         []string `json:"piArgs,omitempty"`
}

type Execution struct {
	ID                                              string
	CallerID                                        string
	IdempotencyKey                                  string
	RequestHash                                     string
	EnvironmentName                                 string
	EnvironmentImage                                string
	RuntimeImage                                    string
	Protocols                                       []string
	Models                                          []string
	MaxRequests                                     int
	MaxConcurrent                                   int
	InputSHA256                                     string
	InputBytes                                      int64
	InputPresent                                    bool
	ReservedArtifact                                int64
	State                                           string
	CreatedAt                                       string
	Call                                            ExecutionCall
	Dependencies                                    []taskenv.DependencyMapping
	CPImage                                         string
	CreationStarted                                 bool
	TokenSHA256, GatewayInstance, PodUID, SecretUID string
	ResourcesCleaned                                bool
	CancelRequestedAt                               string
	Termination                                     *Termination
	Artifact                                        ArtifactStatus
}

// ExecutionAdmission 是受理时的固定限额：并发 execution 数与存储容量。
type ExecutionAdmission struct {
	MaxActive     int
	CapacityBytes int64
}

func CheckAdmission(active int, used, extra int64, adm ExecutionAdmission) error {
	if active >= adm.MaxActive {
		return fmt.Errorf("%d active executions: %w", active, ErrConcurrencyFull)
	}
	if used+extra > adm.CapacityBytes {
		return fmt.Errorf("%d bytes in use: %w", used, ErrStorageFull)
	}
	return nil
}

type ExecutionFiles struct {
	ID                string
	InputPresent      bool
	ArtifactAvailable bool
}
