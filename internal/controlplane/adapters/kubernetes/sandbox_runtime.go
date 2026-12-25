package k8s

import (
	"context"
	"errors"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

// SandboxRuntime is a thin bridge implementing sandbox.Runtime over A2's
// SandboxAdapter without leaking k8s.io types into the sandbox domain package.
type SandboxRuntime struct {
	adapter *SandboxAdapter
}

// NewSandboxRuntime wraps an initialized A2 SandboxAdapter as a sandbox.Runtime.
func NewSandboxRuntime(adapter *SandboxAdapter) (*SandboxRuntime, error) {
	if adapter == nil {
		return nil, errors.New("sandbox runtime requires a non-nil SandboxAdapter")
	}
	return &SandboxRuntime{adapter: adapter}, nil
}

func (r *SandboxRuntime) CreateSecret(ctx context.Context, sandboxID, creationID string, deadlineAt time.Time) sandbox.CreateResult {
	res := r.adapter.CreateSandboxSecretWithCreationID(ctx, sandboxID, creationID, deadlineAt)
	return sandbox.CreateResult{
		Name:    res.Name,
		UID:     res.UID,
		Outcome: string(res.Outcome),
		Err:     res.Err,
	}
}

func (r *SandboxRuntime) CreatePod(ctx context.Context, spec sandbox.PodSpec) sandbox.CreateResult {
	res := r.adapter.CreateSandboxPod(ctx, SandboxPodSpec{
		SandboxID:                  spec.SandboxID,
		CreationID:                 spec.CreationID,
		TemplateImage:              spec.TemplateImage,
		DaemonImage:                spec.DaemonImage,
		UID:                        spec.UID,
		GID:                        spec.GID,
		DeadlineAt:                 spec.DeadlineAt,
		IdleTimeoutSeconds:         spec.IdleTimeoutSeconds,
		CPURequestMillis:           spec.CPURequestMillis,
		CPULimitMillis:             spec.CPULimitMillis,
		MemoryRequestMiB:           spec.MemoryRequestMiB,
		MemoryLimitMiB:             spec.MemoryLimitMiB,
		EphemeralStorageRequestMiB: spec.EphemeralStorageRequestMiB,
		EphemeralStorageLimitMiB:   spec.EphemeralStorageLimitMiB,
		WorkVolumeMiB:              spec.WorkVolumeMiB,
		DaemonStateMiB:             spec.DaemonStateMiB,
		TemplateEnv:                spec.TemplateEnv,
	})
	return sandbox.CreateResult{
		Name:    res.Name,
		UID:     res.UID,
		Outcome: string(res.Outcome),
		Err:     res.Err,
	}
}

func (r *SandboxRuntime) GetSecret(ctx context.Context, sandboxID string) (sandbox.ObservedSecret, error) {
	obs, err := r.adapter.GetSandboxSecret(ctx, sandboxID)
	if err != nil {
		return sandbox.ObservedSecret{}, err
	}
	return mapObservedSecret(obs), nil
}

func (r *SandboxRuntime) GetSecretForCleanup(ctx context.Context, sandboxID string) (sandbox.ObservedSecret, error) {
	obs, err := r.adapter.GetSandboxSecretForCleanup(ctx, sandboxID)
	if err != nil {
		return sandbox.ObservedSecret{}, err
	}
	return mapObservedSecret(obs), nil
}

func (r *SandboxRuntime) GetPod(ctx context.Context, sandboxID string) (sandbox.ObservedPod, error) {
	obs, err := r.adapter.GetSandboxPod(ctx, sandboxID)
	if err != nil {
		return sandbox.ObservedPod{}, err
	}
	return mapObservedPod(obs), nil
}

func (r *SandboxRuntime) GetPodForCleanup(ctx context.Context, sandboxID string) (sandbox.ObservedPod, error) {
	obs, err := r.adapter.GetSandboxPodForCleanup(ctx, sandboxID)
	if err != nil {
		return sandbox.ObservedPod{}, err
	}
	return mapObservedPod(obs), nil
}

func (r *SandboxRuntime) DeletePod(ctx context.Context, sandboxID, expectedUID string) sandbox.DeleteResult {
	res := r.adapter.DeleteSandboxPod(ctx, sandboxID, expectedUID)
	return sandbox.DeleteResult{
		Outcome:     string(res.Outcome),
		Gone:        res.Gone,
		UIDMismatch: res.UIDMismatch,
		Err:         res.Err,
	}
}

func (r *SandboxRuntime) DeleteSecret(ctx context.Context, sandboxID, expectedUID string) sandbox.DeleteResult {
	res := r.adapter.DeleteSandboxSecret(ctx, sandboxID, expectedUID)
	return sandbox.DeleteResult{
		Outcome:     string(res.Outcome),
		Gone:        res.Gone,
		UIDMismatch: res.UIDMismatch,
		Err:         res.Err,
	}
}

func (r *SandboxRuntime) VerifyReady(ctx context.Context, exp sandbox.ReadyExpectation) (daemonv1.ReadyResponse, error) {
	resp, err := r.adapter.VerifySandboxReady(ctx, SandboxReadyExpectation{
		SandboxID:          exp.SandboxID,
		PodUID:             exp.PodUID,
		DeadlineAt:         exp.DeadlineAt,
		IdleTimeoutSeconds: exp.IdleTimeoutSeconds,
	})
	if err != nil {
		return daemonv1.ReadyResponse{}, mapSandboxRuntimeError(err)
	}
	return resp, nil
}

func (r *SandboxRuntime) GetDaemonStatus(ctx context.Context, sandboxID, expectedPodUID string) (daemonv1.StatusResponse, error) {
	resp, err := r.adapter.GetSandboxDaemonStatus(ctx, sandboxID, expectedPodUID)
	if err != nil {
		return daemonv1.StatusResponse{}, mapSandboxRuntimeError(err)
	}
	return resp, nil
}

func (r *SandboxRuntime) IdleFence(ctx context.Context, sandboxID, expectedPodUID string) (daemonv1.IdleFenceResponse, error) {
	resp, err := r.adapter.IdleFenceSandbox(ctx, sandboxID, expectedPodUID)
	if err != nil {
		return daemonv1.IdleFenceResponse{}, mapSandboxRuntimeError(err)
	}
	return resp, nil
}

func (r *SandboxRuntime) StopDaemon(ctx context.Context, sandboxID, expectedPodUID string, req daemonv1.StopRequest) (daemonv1.StopResponse, error) {
	resp, err := r.adapter.StopSandboxDaemon(ctx, sandboxID, expectedPodUID, req)
	if err != nil {
		return daemonv1.StopResponse{}, mapSandboxRuntimeError(err)
	}
	return resp, nil
}

func mapObservedSecret(obs ObservedSecret) sandbox.ObservedSecret {
	return sandbox.ObservedSecret{
		Exists:     obs.Exists,
		Name:       obs.Name,
		UID:        obs.UID,
		Owned:      obs.Owned,
		CreationID: obs.CreationID,
	}
}

func mapObservedPod(obs ObservedPod) sandbox.ObservedPod {
	return sandbox.ObservedPod{
		Exists:              obs.Exists,
		Name:                obs.Name,
		UID:                 obs.UID,
		IP:                  obs.IP,
		Phase:               string(obs.Phase),
		Deleting:            obs.Deleting,
		PodReason:           obs.PodReason,
		ContainerTerminated: obs.ContainerTerminated,
		ExitCode:            obs.ExitCode,
		TerminationReason:   obs.TerminationReason,
		FinishedAt:          obs.FinishedAt,
		Owned:               obs.Owned,
		CreationID:          obs.CreationID,
	}
}

func mapSandboxRuntimeError(err error) error {
	var apiErr *SandboxDaemonAPIError
	if errors.As(err, &apiErr) {
		return &sandbox.DaemonAPIError{StatusCode: apiErr.StatusCode, Body: apiErr.Body}
	}
	switch {
	case errors.Is(err, ErrSandboxTLSNotConfigured):
		return sandbox.ErrRuntimeTLSNotConfigured
	case errors.Is(err, ErrSandboxPodNotFound):
		return sandbox.ErrRuntimePodNotFound
	case errors.Is(err, ErrSandboxOwnershipMismatch):
		return sandbox.ErrRuntimeOwnershipMismatch
	case errors.Is(err, ErrSandboxPodUIDMismatch):
		return sandbox.ErrRuntimePodUIDMismatch
	case errors.Is(err, ErrSandboxPodNotRunning):
		return sandbox.ErrRuntimePodNotRunning
	case errors.Is(err, ErrSandboxTLSIdentity):
		return sandbox.ErrRuntimeTLSIdentity
	case errors.Is(err, ErrSandboxDaemonUnreachable):
		return sandbox.ErrRuntimeDaemonUnreachable
	case errors.Is(err, ErrSandboxIdentityInvalid):
		return sandbox.ErrRuntimeIdentityInvalid
	default:
		return err
	}
}
