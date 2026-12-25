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

func (r *SandboxRuntime) CreateSecret(ctx context.Context, sandboxID, creationID string, deadlineAt time.Time, gatewayToken string) sandbox.CreateResult {
	res := r.adapter.CreateSandboxSecretWithGatewayToken(ctx, sandboxID, creationID, deadlineAt, gatewayToken)
	return sandbox.CreateResult{
		Name:    res.Name,
		UID:     res.UID,
		Outcome: string(res.Outcome),
		Err:     res.Err,
	}
}

func (r *SandboxRuntime) ReadSecretGatewayToken(ctx context.Context, sandboxID, expectedSecretUID, expectedCreationID, expectedTokenSHA256 string) (string, error) {
	tok, err := r.adapter.ReadSandboxGatewayToken(ctx, sandboxID, expectedSecretUID, expectedCreationID, expectedTokenSHA256)
	if err != nil {
		return "", mapSandboxRuntimeError(err)
	}
	return tok, nil
}

func (r *SandboxRuntime) CreatePod(ctx context.Context, spec sandbox.PodSpec) sandbox.CreateResult {
	res := r.adapter.CreateSandboxPod(ctx, SandboxPodSpec{
		SandboxID:                  spec.SandboxID,
		CreationID:                 spec.CreationID,
		Network:                    spec.Network,
		GatewayClusterIP:           spec.GatewayClusterIP,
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
		Network:            exp.Network,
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

func (r *SandboxRuntime) StreamUpload(ctx context.Context, req sandbox.UploadStreamRequest) (daemonv1.UploadState, int, error) {
	resp, status, err := r.adapter.StreamSandboxUpload(ctx, SandboxUploadStreamRequest{
		SandboxID:        req.SandboxID,
		ExpectedPodUID:   req.ExpectedPodUID,
		UploadKey:        req.UploadKey,
		Mode:             req.Mode,
		Target:           req.Target,
		ContentSHA256:    req.ContentSHA256,
		ContentType:      req.ContentType,
		UploadDeadlineAt: req.UploadDeadlineAt,
		MaxDuration:      req.MaxDuration,
		IdleTimeout:      req.IdleTimeout,
		Body:             req.Body,
	})
	if err != nil {
		return daemonv1.UploadState{}, status, mapSandboxRuntimeError(err)
	}
	return resp, status, nil
}

func (r *SandboxRuntime) GetUpload(ctx context.Context, sandboxID, expectedPodUID, uploadKey string, useCleanupBudget bool) (daemonv1.UploadState, error) {
	resp, err := r.adapter.GetSandboxUpload(ctx, sandboxID, expectedPodUID, uploadKey, useCleanupBudget)
	if err != nil {
		return daemonv1.UploadState{}, mapSandboxRuntimeError(err)
	}
	return resp, nil
}

func (r *SandboxRuntime) FenceUploadAbsent(ctx context.Context, sandboxID, expectedPodUID, uploadKey string, useCleanupBudget bool) (daemonv1.UploadFenceAbsentResponse, error) {
	resp, err := r.adapter.FenceSandboxUploadAbsent(ctx, sandboxID, expectedPodUID, uploadKey, useCleanupBudget)
	if err != nil {
		return daemonv1.UploadFenceAbsentResponse{}, mapSandboxRuntimeError(err)
	}
	return resp, nil
}

func (r *SandboxRuntime) StreamExport(ctx context.Context, sandboxID, expectedPodUID string, req daemonv1.ExportRequest, maxDuration, idleTimeout time.Duration) (*sandbox.ExportStream, error) {
	stream, err := r.adapter.StreamSandboxExport(ctx, sandboxID, expectedPodUID, req, maxDuration, idleTimeout)
	if err != nil {
		return nil, mapSandboxRuntimeError(err)
	}
	return &sandbox.ExportStream{
		ContentType:  stream.ContentType,
		ExportFormat: stream.ExportFormat,
		Source:       stream.Source,
		Body:         stream.Body,
	}, nil
}

func (r *SandboxRuntime) SubmitExec(ctx context.Context, sandboxID, expectedPodUID string, req daemonv1.ExecRequest, gwCreds *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error) {
	var adapterCreds *SandboxGatewayExecCredentials
	if gwCreds != nil {
		adapterCreds = &SandboxGatewayExecCredentials{
			URL:   gwCreds.URL,
			Token: gwCreds.Token,
		}
	}
	resp, status, err := r.adapter.SubmitSandboxExec(ctx, sandboxID, expectedPodUID, req, adapterCreds)
	if err != nil {
		return daemonv1.ExecState{}, status, mapSandboxRuntimeError(err)
	}
	return resp, status, nil
}

func (r *SandboxRuntime) ListExecs(ctx context.Context, sandboxID, expectedPodUID string, useCleanupBudget bool) ([]daemonv1.ExecState, error) {
	items, err := r.adapter.ListSandboxExecs(ctx, sandboxID, expectedPodUID, useCleanupBudget)
	if err != nil {
		return nil, mapSandboxRuntimeError(err)
	}
	return items, nil
}

func (r *SandboxRuntime) GetExec(ctx context.Context, sandboxID, expectedPodUID, execID string, waitMs int, useCleanupBudget bool) (daemonv1.ExecState, error) {
	resp, err := r.adapter.GetSandboxExec(ctx, sandboxID, expectedPodUID, execID, waitMs, useCleanupBudget)
	if err != nil {
		return daemonv1.ExecState{}, mapSandboxRuntimeError(err)
	}
	return resp, nil
}

func (r *SandboxRuntime) FenceExecAbsent(ctx context.Context, sandboxID, expectedPodUID, execID string, useCleanupBudget bool) (daemonv1.ExecFenceAbsentResponse, error) {
	resp, err := r.adapter.FenceSandboxExecAbsent(ctx, sandboxID, expectedPodUID, execID, useCleanupBudget)
	if err != nil {
		return daemonv1.ExecFenceAbsentResponse{}, mapSandboxRuntimeError(err)
	}
	return resp, nil
}

func (r *SandboxRuntime) KillExec(ctx context.Context, sandboxID, expectedPodUID, execID string, graceSec int) (daemonv1.ExecState, int, error) {
	resp, status, err := r.adapter.KillSandboxExec(ctx, sandboxID, expectedPodUID, execID, graceSec)
	if err != nil {
		return daemonv1.ExecState{}, status, mapSandboxRuntimeError(err)
	}
	return resp, status, nil
}

func (r *SandboxRuntime) ReadExecLogs(ctx context.Context, sandboxID, expectedPodUID, execID, stream string, offset, maxBytes int64) (sandbox.ExecLogSlice, error) {
	slice, err := r.adapter.ReadSandboxExecLogs(ctx, sandboxID, expectedPodUID, execID, stream, offset, maxBytes)
	if err != nil {
		return sandbox.ExecLogSlice{}, mapSandboxRuntimeError(err)
	}
	return sandbox.ExecLogSlice{
		Stream:       slice.Stream,
		Offset:       slice.Offset,
		NextOffset:   slice.NextOffset,
		TotalBytes:   slice.TotalBytes,
		EmittedBytes: slice.EmittedBytes,
		Truncated:    slice.Truncated,
		EOF:          slice.EOF,
		SliceSHA256:  slice.SliceSHA256,
		Source:       slice.Source,
		Data:         slice.Data,
	}, nil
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
	var mapped error
	switch {
	case errors.Is(err, ErrSandboxTLSNotConfigured):
		mapped = sandbox.ErrRuntimeTLSNotConfigured
	case errors.Is(err, ErrSandboxPodNotFound):
		mapped = sandbox.ErrRuntimePodNotFound
	case errors.Is(err, ErrSandboxOwnershipMismatch):
		mapped = sandbox.ErrRuntimeOwnershipMismatch
	case errors.Is(err, ErrSandboxPodUIDMismatch):
		mapped = sandbox.ErrRuntimePodUIDMismatch
	case errors.Is(err, ErrSandboxPodNotRunning):
		mapped = sandbox.ErrRuntimePodNotRunning
	case errors.Is(err, ErrSandboxTLSIdentity):
		mapped = sandbox.ErrRuntimeTLSIdentity
	case errors.Is(err, ErrSandboxDaemonUnreachable):
		mapped = sandbox.ErrRuntimeDaemonUnreachable
	case errors.Is(err, ErrSandboxDaemonTimeout):
		mapped = sandbox.ErrRuntimeDaemonTimeout
	case errors.Is(err, ErrSandboxIdentityInvalid):
		mapped = sandbox.ErrRuntimeIdentityInvalid
	case errors.Is(err, ErrSandboxSecretInvalid):
		mapped = sandbox.ErrRuntimeSecretInvalid
	default:
		mapped = err
	}
	if errors.Is(err, ErrSandboxPreDialFailed) {
		return sandbox.WrapPreDialError(mapped)
	}
	return mapped
}
