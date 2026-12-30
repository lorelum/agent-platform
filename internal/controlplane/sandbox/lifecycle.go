package sandbox

import (
	"context"
	"errors"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

// ---- Active (provisioning & ready) reconciliation ----

func (s *Service) reconcileActive(ctx context.Context, id string) bool {
	rec, err := s.store.GetSandboxInternal(ctx, id)
	if err != nil {
		return false
	}
	switch rec.State {
	case StateProvisioning:
		return s.reconcileProvisioning(ctx, rec)
	case StateReady:
		return s.reconcileReady(ctx, rec)
	case StateTerminating:
		return true
	default:
		return false
	}
}

// A storage outage is not evidence of revocation. Retry on the next pass.
func (s *Service) provisionAuthorizationFailure(ctx context.Context, id string, err error) bool {
	if errors.Is(err, ErrUnavailable) {
		return false
	}
	return s.failProvisioning(ctx, id, ReasonProvisioningFailed, false)
}

func (s *Service) reconcileProvisioning(ctx context.Context, rec Sandbox) bool {
	deadlineAt, err := parseTimestamp(rec.DeadlineAt)
	if err != nil {
		return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
	}
	provDeadlineAt, err := parseTimestamp(rec.ProvisioningDeadlineAt)
	if err != nil {
		provDeadlineAt = deadlineAt
	}

	// If Pod creation has already been attempted (succeeded or unknown), inspect
	// kubelet facts FIRST before applying wall-clock deadline so earlier OOMKilled
	// or abnormal exits are never overwritten after a CP restart.
	if rec.PodOp == OpSucceeded || rec.PodOp == OpUnknown {
		return s.reconcileProvisioningPod(ctx, rec, deadlineAt, provDeadlineAt)
	}
	if rec.PodOp == OpRejected {
		return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, true)
	}

	// Pod has never been started: check deadlines and current authorization before
	// gateway registration, Secret, or Pod creation.
	now := s.now()
	if !now.Before(deadlineAt) {
		return s.failProvisioning(ctx, rec.ID, ReasonDeadlineExceeded, false)
	}
	if !now.Before(provDeadlineAt) {
		return s.failProvisioning(ctx, rec.ID, ReasonProvisioningTimeout, false)
	}
	gwPolicy, authErr := s.authorizeExistingNetwork(ctx, &rec)
	if authErr != nil {
		return s.provisionAuthorizationFailure(ctx, rec.ID, authErr)
	}

	// Step 0 (gateway-enabled modes): CAS in-flight registration intent, single-shot PUT, and
	// confirm registration BEFORE creating Secret or Pod. Plaintext token lives ONLY
	// in memory during this provisioning pass and is never persisted to SQLite.
	var plaintextGatewayToken string
	if gwPolicy != nil {
		var proceed, nudge bool
		plaintextGatewayToken, proceed, nudge = s.ensureGatewayAuthForProvisioning(ctx, &rec, deadlineAt, gwPolicy)
		if !proceed {
			return nudge
		}
		if _, err := s.authorizeExistingNetwork(ctx, &rec); err != nil {
			return s.provisionAuthorizationFailure(ctx, rec.ID, err)
		}
		now = s.now()
		if !now.Before(deadlineAt) {
			return s.failProvisioning(ctx, rec.ID, ReasonDeadlineExceeded, false)
		}
		if !now.Before(provDeadlineAt) {
			return s.failProvisioning(ctx, rec.ID, ReasonProvisioningTimeout, false)
		}
	}

	// Step 1: Ensure Secret exists and is verified ours before creating Pod.
	secHandle := s.secretHandle(rec, false)
	switch rec.SecretOp {
	case OpNeverStarted:
		if daemonv1.NetworkRequiresGateway(rec.Network) && plaintextGatewayToken == "" {
			// Crash between gateway registration confirmation and Secret creation:
			// plaintext token cannot be recovered and must NEVER be re-signed.
			return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
		}
		started, err := s.store.BeginSecretCreate(ctx, rec.ID, s.now())
		if err != nil || !started {
			return false
		}
		res := s.runtime.CreateSecret(ctx, rec.ID, rec.CreationID, deadlineAt, plaintextGatewayToken)
		proceed, nudge := s.handleProvisionCreateResult(ctx, rec, secHandle, res, false)
		if !proceed {
			return nudge
		}
		rec, err = s.store.GetSandboxInternal(ctx, rec.ID)
		if err != nil || rec.State != StateProvisioning {
			return true
		}
	case OpUnknown:
		if !s.resolveUnknownProvision(ctx, rec, secHandle) {
			return false
		}
		rec, err = s.store.GetSandboxInternal(ctx, rec.ID)
		if err != nil || rec.State != StateProvisioning {
			return true
		}
		if daemonv1.NetworkRequiresGateway(rec.Network) {
			proceed, nudge := s.verifySecretBeforePod(ctx, rec)
			if !proceed {
				return nudge
			}
		}
	case OpRejected:
		return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
	case OpSucceeded:
		// Crash-recovery guard: Secret succeeded earlier while Pod never started.
		// Verify original Secret UID, ownership labels, creationID, and (for gateway modes)
		// token digest are still intact before mounting it into a new Pod.
		proceed, nudge := s.verifySecretBeforePod(ctx, rec)
		if !proceed {
			return nudge
		}
	}

	// Re-check deadlines right before initiating Pod creation.
	now = s.now()
	if !now.Before(deadlineAt) {
		return s.failProvisioning(ctx, rec.ID, ReasonDeadlineExceeded, false)
	}
	if !now.Before(provDeadlineAt) {
		return s.failProvisioning(ctx, rec.ID, ReasonProvisioningTimeout, false)
	}

	if _, err := s.authorizeExistingNetwork(ctx, &rec); err != nil {
		return s.provisionAuthorizationFailure(ctx, rec.ID, err)
	}
	// Step 2: Create Pod.
	var gwClusterIP string
	if daemonv1.NetworkRequiresGateway(rec.Network) {
		if s.gatewayClusterIP == "" {
			return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
		}
		gwClusterIP = s.gatewayClusterIP
	}
	started, err := s.store.BeginPodCreate(ctx, rec.ID, s.now())
	if err != nil || !started {
		return false
	}
	res := s.runtime.CreatePod(ctx, PodSpec{
		SandboxID:                  rec.ID,
		CreationID:                 rec.CreationID,
		Network:                    rec.Network,
		GatewayClusterIP:           gwClusterIP,
		TemplateImage:              rec.TemplateSnapshot.ImageDigest,
		DaemonImage:                rec.TemplateSnapshot.DaemonImageDigest,
		UID:                        rec.TemplateSnapshot.UID,
		GID:                        rec.TemplateSnapshot.GID,
		DeadlineAt:                 deadlineAt,
		IdleTimeoutSeconds:         rec.IdleTimeoutSeconds,
		CPURequestMillis:           StandardCPURequestMillis,
		CPULimitMillis:             rec.TemplateSnapshot.CPUMillis,
		MemoryRequestMiB:           StandardMemoryRequestMiB,
		MemoryLimitMiB:             rec.TemplateSnapshot.MemoryMiB,
		EphemeralStorageRequestMiB: StandardEphemeralRequestMiB,
		EphemeralStorageLimitMiB:   rec.TemplateSnapshot.EphemeralStorageMiB,
		WorkVolumeMiB:              rec.TemplateSnapshot.WorkVolumeMiB,
		DaemonStateMiB:             StandardDaemonStateMiB,
		TemplateEnv:                rec.TemplateEnv,
	})
	podHandle := s.podHandle(rec, false)
	proceed, nudge := s.handleProvisionCreateResult(ctx, rec, podHandle, res, true)
	if !proceed {
		return nudge
	}
	rec, err = s.store.GetSandboxInternal(ctx, rec.ID)
	if err != nil || rec.State != StateProvisioning {
		return true
	}
	return s.reconcileProvisioningPod(ctx, rec, deadlineAt, provDeadlineAt)
}

func (s *Service) verifySecretBeforePod(ctx context.Context, rec Sandbox) (proceed, nudge bool) {
	obs, err := s.runtime.GetSecret(ctx, rec.ID)
	if err != nil {
		return false, false
	}
	presence := classifyObjectPresence(
		objectObservation{Exists: obs.Exists, UID: obs.UID, Owned: obs.Owned, CreationID: obs.CreationID},
		rec.SecretUID, rec.CreationID,
	)
	switch presence {
	case presenceOwnedMatch:
		if daemonv1.NetworkRequiresGateway(rec.Network) {
			if _, tokErr := s.runtime.ReadSecretGatewayToken(ctx, rec.ID, rec.SecretUID, rec.CreationID, rec.GatewayTokenSHA256); tokErr != nil {
				if errors.Is(tokErr, ErrRuntimeSecretInvalid) {
					return false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, true)
				}
				return false, false
			}
		}
		return true, false
	case presenceAbsent, presenceReplaced:
		// Original Secret is proven gone; mark secret cleaned only if persisted cleanly.
		if err := s.store.MarkSandboxSecretCleaned(ctx, rec.ID, s.now()); err != nil {
			s.logger.Error("mark sandbox secret cleaned failed", "sandbox_id", rec.ID)
			return false, false
		}
		return false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, true)
	case presenceTamperedSameUID:
		// Same Secret UID still exists but labels/creationID were altered; never mount or delete it.
		if s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, true) {
			s.flagUnresolved(ctx, rec, "Secret with recorded UID lost ownership labels or creation-id; manual verification required")
			return false, true
		}
		return false, false
	default:
		return false, false
	}
}

func (s *Service) handleProvisionCreateResult(ctx context.Context, rec Sandbox, h resourceHandle, res CreateResult, isPod bool) (proceed, nudge bool) {
	switch res.Outcome {
	case OpSucceeded:
		if err := h.recordOp(ctx, OpSucceeded, res.UID, false); err != nil {
			// Do not proceed assuming UID was persisted; next cycle recovers via persisted unknown.
			s.logger.Error("record sandbox resource create success failed", "sandbox_id", rec.ID, "resource", h.kind)
			return false, false
		}
		return true, false
	case OpNeverStarted, OpRejected:
		if err := h.recordOp(ctx, OpRejected, "", true); err != nil {
			// Failed to persist rejected outcome: stay unknown and re-verify on next cycle.
			s.logger.Error("record sandbox resource create rejection failed", "sandbox_id", rec.ID, "resource", h.kind)
			return false, false
		}
		return false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, isPod)
	case OpAlreadyExists:
		obs, err := h.get(ctx)
		if err != nil {
			return false, false
		}
		switch classifyObjectPresence(obs, "", h.creationID) {
		case presenceOwnedMatch:
			if err := h.recordOp(ctx, OpSucceeded, obs.UID, false); err != nil {
				s.logger.Error("record sandbox resource claim failed", "sandbox_id", rec.ID, "resource", h.kind)
				return false, false
			}
			return true, false
		case presenceForeignUnknown:
			// Foreign object caused 409 AlreadyExists; our Create did not create it. Never touch it.
			if err := h.recordOp(ctx, OpRejected, "", true); err != nil {
				s.logger.Error("record sandbox foreign AlreadyExists rejection failed", "sandbox_id", rec.ID, "resource", h.kind)
				return false, false
			}
			return false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, isPod)
		default:
			// Ambiguous 409 followed by 404 or empty UID: stay unknown and stop provisioning without rebuilding.
			return false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
		}
	default:
		// OutcomeUnknown: inspect once, never rebuild or treat 404 as absent.
		return s.resolveUnknownProvision(ctx, rec, h), false
	}
}

func (s *Service) resolveUnknownProvision(ctx context.Context, rec Sandbox, h resourceHandle) bool {
	obs, err := h.get(ctx)
	if err != nil {
		return false
	}
	switch classifyObjectPresence(obs, "", h.creationID) {
	case presenceOwnedMatch:
		if err := h.recordOp(ctx, OpSucceeded, obs.UID, false); err != nil {
			s.logger.Error("record sandbox unknown recovery claim failed", "sandbox_id", rec.ID, "resource", h.kind)
			return false
		}
		return true
	case presenceForeignUnknown:
		if s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false) {
			s.flagUnresolved(ctx, rec, "foreign "+h.kind+" occupies expected sandbox name; manual verification required")
		}
		return false
	default:
		// 404 while op=unknown: NEVER rebuild and NEVER conclude absent.
		return false
	}
}

func (s *Service) reconcileProvisioningPod(ctx context.Context, rec Sandbox, deadlineAt, provDeadlineAt time.Time) bool {
	obs, err := s.runtime.GetPod(ctx, rec.ID)
	if err != nil {
		// Transient K8s error != Pod absent. Once past deadlineAt or provDeadlineAt,
		// fence immediately into terminating with NULL terminationReason so cleanup
		// determines the true attribution from kubelet facts before deleting the Pod.
		now := s.now()
		if !now.Before(deadlineAt) || !now.Before(provDeadlineAt) {
			return s.failProvisioning(ctx, rec.ID, "", false)
		}
		return false
	}

	if rec.PodOp == OpUnknown {
		presence := classifyObjectPresence(
			objectObservation{Exists: obs.Exists, UID: obs.UID, Owned: obs.Owned, CreationID: obs.CreationID},
			"", rec.CreationID,
		)
		switch presence {
		case presenceOwnedMatch:
			if err := s.store.RecordPodOutcome(ctx, rec.ID, OpSucceeded, obs.UID, false, s.now()); err != nil {
				s.logger.Error("record sandbox pod recovery claim failed", "sandbox_id", rec.ID)
				return false
			}
			rec.PodOp = OpSucceeded
			rec.PodUID = obs.UID
		case presenceForeignUnknown:
			if s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false) {
				s.flagUnresolved(ctx, rec, "foreign Pod occupies expected sandbox name; manual verification required")
			}
			return true
		default:
			// Unknown Pod still 404: apply provisioning/absolute deadline and
			// lost-authorization guard without marking pod_cleaned.
			now := s.now()
			if !now.Before(deadlineAt) {
				return s.failProvisioning(ctx, rec.ID, ReasonDeadlineExceeded, false)
			}
			if !now.Before(provDeadlineAt) {
				return s.failProvisioning(ctx, rec.ID, ReasonProvisioningTimeout, false)
			}
			if _, err := s.authorizeExistingNetwork(ctx, &rec); err != nil {
				return s.provisionAuthorizationFailure(ctx, rec.ID, err)
			}
			return false
		}
	}

	presence := classifyObjectPresence(
		objectObservation{Exists: obs.Exists, UID: obs.UID, Owned: obs.Owned, CreationID: obs.CreationID},
		rec.PodUID, rec.CreationID,
	)
	switch presence {
	case presenceAbsent, presenceReplaced:
		return s.failProvisioning(ctx, rec.ID, ReasonPodLost, true)
	case presenceTamperedSameUID:
		if s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false) {
			s.flagUnresolved(ctx, rec, "Pod with recorded UID lost ownership labels or creation-id; manual verification required")
		}
		return true
	case presenceInvalidObservation:
		return false
	}

	// Owned matching Pod: check kubelet termination facts FIRST (before wall-clock deadlines).
	if obs.ContainerTerminated || obs.Phase == PodPhaseFailed || obs.Phase == PodPhaseSucceeded {
		reason := classifyKubeletTermination(obs, deadlineAt, ReasonProvisioningFailed)
		return s.failProvisioning(ctx, rec.ID, reason, false)
	}
	if obs.Deleting {
		return s.failProvisioning(ctx, rec.ID, ReasonPodLost, false)
	}

	// Pod has not exited yet: check wall-clock deadlines and current authorization
	// AFTER preserving original Pod UID and kubelet termination facts above.
	now := s.now()
	if !now.Before(deadlineAt) {
		return s.failProvisioning(ctx, rec.ID, ReasonDeadlineExceeded, false)
	}
	if !now.Before(provDeadlineAt) {
		return s.failProvisioning(ctx, rec.ID, ReasonProvisioningTimeout, false)
	}
	if _, err := s.authorizeExistingNetwork(ctx, &rec); err != nil {
		return s.provisionAuthorizationFailure(ctx, rec.ID, err)
	}
	if obs.Phase != PodPhaseRunning || obs.IP == "" {
		return false
	}

	ready, err := s.runtime.VerifyReady(ctx, ReadyExpectation{
		SandboxID:          rec.ID,
		PodUID:             rec.PodUID,
		Network:            rec.Network,
		DeadlineAt:         deadlineAt,
		IdleTimeoutSeconds: rec.IdleTimeoutSeconds,
	})
	if err != nil {
		if errors.Is(err, ErrRuntimeDaemonUnreachable) || errors.Is(err, ErrRuntimePodNotRunning) {
			return false
		}
		var apiErr *DaemonAPIError
		if errors.As(err, &apiErr) {
			switch apiErr.Body.Code {
			case daemonv1.ErrCodeDeadlineExpired:
				return s.failProvisioning(ctx, rec.ID, ReasonDeadlineExceeded, false)
			case daemonv1.ErrCodeDaemonUnhealthy:
				return s.failProvisioning(ctx, rec.ID, ReasonDaemonUnhealthy, false)
			default:
				return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
			}
		}
		if errors.Is(err, ErrRuntimeTLSIdentity) ||
			errors.Is(err, ErrRuntimeIdentityInvalid) ||
			errors.Is(err, ErrRuntimePodUIDMismatch) ||
			errors.Is(err, ErrRuntimeOwnershipMismatch) {
			return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
		}
		return false
	}

	// A gateway restart during provisioning invalidates the registration.
	if daemonv1.NetworkRequiresGateway(rec.Network) {
		if rec.GatewayAuthOp != OpSucceeded || rec.GatewayInstanceID == "" {
			return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
		}
		gwCtx, gwCancel := context.WithTimeout(ctx, s.gatewayCallTimeout)
		curInst, instErr := s.gateway.ExecutionInstance(gwCtx)
		gwCancel()
		if instErr != nil || curInst == "" {
			return s.failProvisioning(ctx, rec.ID, ReasonGatewayUnavailable, false)
		}
		if curInst != rec.GatewayInstanceID {
			return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
		}
	}

	if _, err := s.authorizeExistingNetwork(ctx, &rec); err != nil {
		return s.provisionAuthorizationFailure(ctx, rec.ID, err)
	}
	publishNow := s.now()
	if !publishNow.Before(deadlineAt) {
		return s.failProvisioning(ctx, rec.ID, ReasonDeadlineExceeded, false)
	}
	if !publishNow.Before(provDeadlineAt) {
		return s.failProvisioning(ctx, rec.ID, ReasonProvisioningTimeout, false)
	}
	daemonLimit := int(ready.ExecMaxTimeoutSeconds)
	if daemonLimit == 0 {
		daemonLimit = daemonv1.LegacyExecMaxTimeoutSeconds
	}
	applied, err := s.store.MarkSandboxReady(ctx, rec.ID, rec.PodUID, daemonLimit, publishNow)
	if err != nil {
		s.logger.Error("mark sandbox ready failed", "sandbox_id", rec.ID)
		return false
	}
	return !applied
}

func (s *Service) failProvisioning(ctx context.Context, id, reason string, podCleaned bool) bool {
	applied, err := s.store.TransitionSandboxTerminating(ctx, id, StateProvisioning, reason, podCleaned, s.now())
	if err != nil {
		s.logger.Error("transition provisioning sandbox terminating failed", "sandbox_id", id)
		return false
	}
	return applied
}

func (s *Service) reconcileReady(ctx context.Context, rec Sandbox) bool {
	deadlineAt, err := parseTimestamp(rec.DeadlineAt)
	if err != nil {
		return false
	}
	// 1. ALWAYS read K8s/kubelet facts FIRST so recovery wall-clock never overwrites
	// earlier OOMKilled / exit 124 / pod_lost termination.
	obs, err := s.runtime.GetPod(ctx, rec.ID)
	if err != nil {
		// K8s error != Pod absent. Past absolute deadlineAt, fence immediately into
		// terminating with NULL terminationReason so cleanup inspects the original Pod
		// and preserves any earlier OOM/exit attribution before deleting it.
		if !s.now().Before(deadlineAt) {
			return s.transitionReadyTerminating(ctx, rec.ID, "", false)
		}
		uNudge := s.checkPendingUploadDeadlineOnK8sError(ctx, rec, deadlineAt)
		eNudge := s.checkPendingExecDeadlineOnK8sError(ctx, rec, deadlineAt)
		return uNudge || eNudge
	}
	presence := classifyObjectPresence(
		objectObservation{Exists: obs.Exists, UID: obs.UID, Owned: obs.Owned, CreationID: obs.CreationID},
		rec.PodUID, rec.CreationID,
	)
	switch presence {
	case presenceAbsent, presenceReplaced:
		applied := s.transitionReadyTerminating(ctx, rec.ID, ReasonPodLost, true)
		if err := s.store.MarkSandboxStartingUploadsUnknown(ctx, rec.ID, s.now()); err != nil {
			s.logger.Error("mark starting uploads unknown on pod loss failed", "sandbox_id", rec.ID, "err", err)
		}
		if err := s.store.MarkSandboxExecsLostOnPodLoss(ctx, rec.ID, true, s.now()); err != nil {
			s.logger.Error("mark non-terminal execs lost on pod loss failed", "sandbox_id", rec.ID, "err", err)
		}
		return applied
	case presenceTamperedSameUID:
		if s.transitionReadyTerminating(ctx, rec.ID, ReasonPodLost, false) {
			s.flagUnresolved(ctx, rec, "Pod with recorded UID lost ownership labels or creation-id; manual verification required")
			return true
		}
		return false
	case presenceInvalidObservation:
		return false
	}

	if obs.ContainerTerminated || obs.Phase == PodPhaseFailed || obs.Phase == PodPhaseSucceeded {
		applied := s.transitionReadyTerminating(ctx, rec.ID, classifyKubeletTermination(obs, deadlineAt, ReasonPodLost), false)
		if err := s.store.MarkSandboxStartingUploadsUnknown(ctx, rec.ID, s.now()); err != nil {
			s.logger.Error("mark starting uploads unknown on container exit failed", "sandbox_id", rec.ID, "err", err)
		}
		if err := s.store.MarkSandboxExecsLostOnPodLoss(ctx, rec.ID, true, s.now()); err != nil {
			s.logger.Error("mark non-terminal execs lost on container exit failed", "sandbox_id", rec.ID, "err", err)
		}
		return applied
	}
	if obs.Deleting {
		return s.transitionReadyTerminating(ctx, rec.ID, ReasonPodLost, false)
	}

	// 2. Pod is still live: check absolute deadline (does not require daemon agreement).
	if !s.now().Before(deadlineAt) {
		return s.transitionReadyTerminating(ctx, rec.ID, ReasonDeadlineExceeded, false)
	}

	// 2b. Reconcile any pending (starting/unknown) upload or unconfirmed exec before idle
	// checks so recovery/convergence is never delayed by idle polling or ready intervals.
	if handled, shouldNudge := s.reconcilePendingUploadOnReady(ctx, rec, deadlineAt); handled {
		return shouldNudge
	}
	if handled, shouldNudge := s.reconcilePendingExecOnReady(ctx, rec, deadlineAt); handled {
		return shouldNudge
	}

	// 3. Query daemon status over A2 mTLS (re-verifying Pod UID and IP).
	status, err := s.runtime.GetDaemonStatus(ctx, rec.ID, rec.PodUID)
	if err != nil {
		var apiErr *DaemonAPIError
		if errors.As(err, &apiErr) && apiErr.Body.Code == daemonv1.ErrCodeDaemonUnhealthy {
			return s.transitionReadyTerminating(ctx, rec.ID, ReasonDaemonUnhealthy, false)
		}
		return false
	}

	// 3b. Sync ALL confirmed non-terminal execs via one batch snapshot before evaluating
	// idle fence or unhealthy transitions; on DB error wait for retry instead of advancing.
	if !s.syncConfirmedActiveExecsOnReady(ctx, rec, status.ActiveOp) {
		return false
	}

	switch status.Lifecycle {
	case daemonv1.LifecycleUnhealthy:
		return s.transitionReadyTerminating(ctx, rec.ID, ReasonDaemonUnhealthy, false)
	case daemonv1.LifecycleDeadlineExpired:
		return s.transitionReadyTerminating(ctx, rec.ID, ReasonDeadlineExceeded, false)
	case daemonv1.LifecycleIdleFenced:
		reason := ReasonIdleTimeout
		if status.FenceReason != nil {
			switch *status.FenceReason {
			case daemonv1.FenceReasonDeadlineExceeded:
				reason = ReasonDeadlineExceeded
			case daemonv1.FenceReasonDaemonUnhealthy:
				reason = ReasonDaemonUnhealthy
			}
		}
		return s.transitionReadyTerminating(ctx, rec.ID, reason, false)
	case daemonv1.LifecycleRunning:
		if status.ActiveOp != nil {
			return false
		}
		idleSince, err1 := parseTimestamp(status.IdleSince)
		serverTime, err2 := parseTimestamp(status.ServerTime)
		if err1 != nil || err2 != nil || serverTime.Sub(idleSince) < time.Duration(rec.IdleTimeoutSeconds)*time.Second {
			return false
		}
		fenceResp, err := s.runtime.IdleFence(ctx, rec.ID, rec.PodUID)
		if err != nil || !fenceResp.Fenced {
			return false
		}
		switch fenceResp.Reason {
		case daemonv1.FenceReasonIdleTimeout:
			return s.transitionReadyTerminating(ctx, rec.ID, ReasonIdleTimeout, false)
		case daemonv1.FenceReasonDeadlineExceeded:
			return s.transitionReadyTerminating(ctx, rec.ID, ReasonDeadlineExceeded, false)
		case daemonv1.FenceReasonDaemonUnhealthy:
			return s.transitionReadyTerminating(ctx, rec.ID, ReasonDaemonUnhealthy, false)
		}
	}
	return false
}

func (s *Service) transitionReadyTerminating(ctx context.Context, id, reason string, podCleaned bool) bool {
	applied, err := s.store.TransitionSandboxTerminating(ctx, id, StateReady, reason, podCleaned, s.now())
	if err != nil {
		s.logger.Error("transition ready sandbox terminating failed", "sandbox_id", id)
		return false
	}
	return applied
}
