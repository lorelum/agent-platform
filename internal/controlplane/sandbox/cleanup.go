package sandbox

import (
	"context"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

// ---- Unified cleanup reconciliation (physical Pod->Secret + gateway auth -> Finalize once) ----

func (s *Service) reconcileTerminating(ctx context.Context, id string, slot chan struct{}) bool {
	defer func() { <-slot }()
	rec, err := s.store.GetSandboxInternal(ctx, id)
	if err != nil || rec.State != StateTerminating {
		return false
	}

	physicalDone := s.reconcileTerminatingPhysical(ctx, &rec)
	if slot == s.cleanupSem && !rec.GatewayAuthCleaned {
		if physicalDone {
			// Wake dequeue immediately and let the next pass handle revocation.
			return true
		}
		// Keep exclusive ownership of this ID, but never wait for the gateway
		// with a physical cleanup slot held. Retry next pass if the pool is busy.
		select {
		case s.revokeSem <- struct{}{}:
			<-slot
			slot = s.revokeSem
		default:
			return false
		}
	}
	gwDone := s.reconcileGatewayAuthCleanup(ctx, &rec, physicalDone)
	if !physicalDone || !gwDone {
		return false
	}

	if rec.TerminationReason == "" {
		reason := s.fallbackTerminationReason(rec)
		if err := s.store.SetSandboxTerminationReasonIfUnset(ctx, rec.ID, reason, s.now()); err != nil {
			s.logger.Error("set fallback sandbox termination reason failed", "sandbox_id", rec.ID)
			return false
		}
		rec.TerminationReason = reason
	}
	applied, err := s.store.FinalizeSandboxTerminated(ctx, rec.ID, s.now())
	if err != nil {
		s.logger.Error("finalize sandbox terminated failed", "sandbox_id", rec.ID)
		return false
	}
	return applied
}

func (s *Service) reconcileTerminatingPhysical(ctx context.Context, rec *Sandbox) bool {
	if !rec.PodCleaned && rec.TerminationReason == "" {
		if !s.attributeTerminatingPod(ctx, rec) {
			return false
		}
		rec.resetCleanupWindow(s.now())
	}

	if !rec.PodCleaned {
		s.probeUploadBeforeDelete(ctx, *rec)
		if !s.probeExecsBeforeDelete(ctx, *rec) {
			if s.pastUnresolvedWindow(*rec) {
				s.flagUnresolved(ctx, *rec, "unable to persist observed exec results before Pod deletion; manual verification required")
			}
			return false
		}
		if !s.cleanupResource(ctx, *rec, s.podHandle(*rec, true), s.tryGracefulStopPod) {
			return false
		}
		rec.PodCleaned = true
		if err := s.store.MarkSandboxStartingUploadsUnknown(ctx, rec.ID, s.now()); err != nil {
			s.logger.Error("mark starting uploads unknown after pod cleanup failed", "sandbox_id", rec.ID, "err", err)
		}
		includeUnknownLost := rec.TerminationReason == ReasonPodLost || rec.TerminationReason == ReasonOOMKilled
		if err := s.store.MarkSandboxExecsLostOnPodLoss(ctx, rec.ID, includeUnknownLost, s.now()); err != nil {
			s.logger.Error("mark non-terminal execs lost after pod cleanup failed", "sandbox_id", rec.ID, "err", err)
		}
		rec.resetCleanupWindow(s.now())
	}

	if !rec.SecretCleaned {
		if !s.cleanupResource(ctx, *rec, s.secretHandle(*rec, true), nil) {
			return false
		}
		rec.SecretCleaned = true
		rec.resetCleanupWindow(s.now())
	}

	return true
}

func (s *Service) attributeTerminatingPod(ctx context.Context, rec *Sandbox) bool {
	if rec.PodOp == OpNeverStarted || rec.PodOp == OpRejected {
		reason := s.fallbackTerminationReason(*rec)
		if err := s.store.SetSandboxTerminationReasonIfUnset(ctx, rec.ID, reason, s.now()); err != nil {
			s.logger.Error("set sandbox termination reason failed", "sandbox_id", rec.ID)
			return false
		}
		rec.TerminationReason = reason
		return true
	}

	obs, err := s.runtime.GetPodForCleanup(ctx, rec.ID)
	if err != nil {
		if s.pastUnresolvedWindow(*rec) {
			s.flagUnresolved(ctx, *rec, "cluster observation error during Pod cleanup attribution; manual verification required")
		}
		return false
	}

	if rec.PodOp == OpUnknown {
		switch classifyObjectPresence(
			objectObservation{Exists: obs.Exists, UID: obs.UID, Owned: obs.Owned, CreationID: obs.CreationID},
			"", rec.CreationID,
		) {
		case presenceOwnedMatch:
			if err := s.store.RecordPodOutcome(ctx, rec.ID, OpSucceeded, obs.UID, false, s.now()); err != nil {
				s.logger.Error("record sandbox cleanup Pod claim failed", "sandbox_id", rec.ID)
				return false
			}
			if err := s.store.ClearSandboxUnresolved(ctx, rec.ID, s.now()); err != nil {
				s.logger.Error("clear sandbox unresolved failed", "sandbox_id", rec.ID)
				return false
			}
			rec.PodOp = OpSucceeded
			rec.PodUID = obs.UID
			rec.resetCleanupWindow(s.now())
		case presenceForeignUnknown:
			s.flagUnresolved(ctx, *rec, "foreign Pod occupies expected sandbox name; manual verification required")
			return false
		default:
			// Unknown Pod still 404: never guess reason or mark cleaned.
			if s.pastUnresolvedWindow(*rec) {
				s.flagUnresolved(ctx, *rec, "Pod creation outcome unknown and not currently observed; retaining slot for manual inspection")
			}
			return false
		}
	}

	if rec.PodUID == "" {
		if s.pastUnresolvedWindow(*rec) {
			s.flagUnresolved(ctx, *rec, "Pod marked succeeded without recorded UID; manual verification required")
		}
		return false
	}

	presence := classifyObjectPresence(
		objectObservation{Exists: obs.Exists, UID: obs.UID, Owned: obs.Owned, CreationID: obs.CreationID},
		rec.PodUID, rec.CreationID,
	)
	var reason string
	switch presence {
	case presenceAbsent, presenceReplaced:
		reason = ReasonPodLost
	case presenceTamperedSameUID:
		s.flagUnresolved(ctx, *rec, "Pod with recorded UID lost ownership labels or creation-id; manual verification required")
		return false
	case presenceInvalidObservation:
		if s.pastUnresolvedWindow(*rec) {
			s.flagUnresolved(ctx, *rec, "Pod observation missing UID during cleanup; manual verification required")
		}
		return false
	case presenceOwnedMatch:
		deadlineAt, _ := parseTimestamp(rec.DeadlineAt)
		if obs.ContainerTerminated || obs.Phase == PodPhaseFailed || obs.Phase == PodPhaseSucceeded {
			fallback := ReasonPodLost
			if rec.ReadyAt == "" {
				fallback = ReasonProvisioningFailed
			}
			reason = classifyKubeletTermination(obs, deadlineAt, fallback)
		} else if obs.Deleting {
			reason = ReasonPodLost
		} else if rec.ReadyAt == "" && !deadlineAt.IsZero() && s.now().Before(deadlineAt) {
			reason = ReasonProvisioningTimeout
		} else {
			reason = ReasonDeadlineExceeded
		}
	}

	if err := s.store.SetSandboxTerminationReasonIfUnset(ctx, rec.ID, reason, s.now()); err != nil {
		s.logger.Error("set sandbox termination reason failed", "sandbox_id", rec.ID)
		return false
	}
	rec.TerminationReason = reason
	return true
}

func (s *Service) fallbackTerminationReason(rec Sandbox) string {
	if rec.CancelRequestedAt != "" {
		if rec.ReadyAt == "" {
			return ReasonCancelledDuringProvisioning
		}
		return ReasonDeletedByCaller
	}
	deadlineAt, _ := parseTimestamp(rec.DeadlineAt)
	provDeadlineAt, _ := parseTimestamp(rec.ProvisioningDeadlineAt)
	now := s.now()
	if rec.ReadyAt == "" && !deadlineAt.IsZero() && now.Before(deadlineAt) {
		if !provDeadlineAt.IsZero() && !now.Before(provDeadlineAt) {
			return ReasonProvisioningTimeout
		}
		return ReasonProvisioningFailed
	}
	return ReasonDeadlineExceeded
}

func (s *Service) tryGracefulStopPod(ctx context.Context, rec Sandbox, podUID string) {
	obs, err := s.runtime.GetPodForCleanup(ctx, rec.ID)
	if err != nil || !obs.Exists || !obs.Owned || obs.UID != podUID || obs.CreationID != rec.CreationID {
		return
	}
	if obs.Deleting || obs.ContainerTerminated || obs.Phase != PodPhaseRunning || obs.IP == "" {
		return
	}
	stopCtx, cancel := context.WithTimeout(ctx, gracefulStopBudget)
	defer cancel()
	grace := daemonv1.DefaultGraceSeconds
	_, _ = s.runtime.StopDaemon(stopCtx, rec.ID, podUID, daemonv1.StopRequest{
		Reason:             mapStopReason(rec.TerminationReason),
		GracePeriodSeconds: &grace,
	})
}

func (s *Service) cleanupResource(
	ctx context.Context,
	rec Sandbox,
	h resourceHandle,
	beforeDelete func(context.Context, Sandbox, string),
) bool {
	switch h.op {
	case OpNeverStarted, OpRejected:
		if err := h.markClean(ctx); err != nil {
			s.logger.Error("mark sandbox resource cleaned failed", "sandbox_id", rec.ID, "resource", h.kind)
			return false
		}
		return true

	case OpUnknown:
		obs, err := h.get(ctx)
		if err != nil {
			if s.pastUnresolvedWindow(rec) {
				s.flagUnresolved(ctx, rec, "cluster observation error while resolving unknown "+h.kind+"; manual verification required")
			}
			return false
		}
		switch classifyObjectPresence(obs, "", h.creationID) {
		case presenceOwnedMatch:
			if err := h.recordOp(ctx, OpSucceeded, obs.UID, false); err != nil {
				s.logger.Error("record sandbox cleanup resource claim failed", "sandbox_id", rec.ID, "resource", h.kind)
				return false
			}
			if err := s.store.ClearSandboxUnresolved(ctx, rec.ID, s.now()); err != nil {
				s.logger.Error("clear sandbox unresolved failed", "sandbox_id", rec.ID)
				return false
			}
			rec.resetCleanupWindow(s.now())
			h.op = OpSucceeded
			h.uid = obs.UID
			// Proceed to delete our newly proven UID below.
		case presenceForeignUnknown:
			s.flagUnresolved(ctx, rec, "foreign "+h.kind+" occupies expected sandbox name; manual verification required")
			return false
		default:
			// 404 while op=unknown: NEVER treat 404 or elapsed time as proof of absence.
			if s.pastUnresolvedWindow(rec) {
				s.flagUnresolved(ctx, rec, h.kind+" creation outcome unknown and not currently observed; retaining slot for manual inspection")
			}
			return false
		}
	}

	// OpSucceeded with known h.uid: observe -> validate -> delete by UID -> re-observe confirm gone.
	if h.uid == "" {
		if s.pastUnresolvedWindow(rec) {
			s.flagUnresolved(ctx, rec, h.kind+" marked succeeded without recorded UID; manual verification required")
		}
		return false
	}

	obs, err := h.get(ctx)
	if err != nil {
		if s.pastUnresolvedWindow(rec) {
			s.flagUnresolved(ctx, rec, "cluster observation error during "+h.kind+" cleanup; manual verification required")
		}
		return false
	}
	switch classifyObjectPresence(obs, h.uid, h.creationID) {
	case presenceAbsent, presenceReplaced:
		if err := h.markClean(ctx); err != nil {
			s.logger.Error("mark sandbox resource cleaned failed", "sandbox_id", rec.ID, "resource", h.kind)
			return false
		}
		return true
	case presenceTamperedSameUID:
		// Same recorded UID still exists without matching ownership labels or creation-id:
		// NEVER delete and NEVER mark cleaned or release active slot.
		s.flagUnresolved(ctx, rec, h.kind+" with recorded UID lost ownership labels or creation-id; manual verification required")
		return false
	case presenceInvalidObservation:
		if s.pastUnresolvedWindow(rec) {
			s.flagUnresolved(ctx, rec, h.kind+" observation missing UID during cleanup; manual verification required")
		}
		return false
	}

	if obs.Deleting {
		if s.pastUnresolvedWindow(rec) {
			s.flagUnresolved(ctx, rec, h.kind+" deletion still pending; manual verification required")
		}
		return false
	}
	if beforeDelete != nil {
		beforeDelete(ctx, rec, h.uid)
	}

	del := h.del(ctx, h.uid)
	if del.Gone {
		// Authoritative 404 from K8s DELETE or pre-check Get.
		if err := h.markClean(ctx); err != nil {
			s.logger.Error("mark sandbox resource cleaned failed", "sandbox_id", rec.ID, "resource", h.kind)
			return false
		}
		return true
	}

	// For UIDMismatch (could be 409 conflict, lost labels on SAME UID, or substitute UID)
	// AND for accepted Delete (Gone=false, could be gone synchronously or stuck on finalizer):
	// ALWAYS re-observe and arbitrate via classifyObjectPresence!
	if del.UIDMismatch || del.Outcome == OpSucceeded {
		postObs, postErr := h.get(ctx)
		if postErr != nil {
			if s.pastUnresolvedWindow(rec) {
				s.flagUnresolved(ctx, rec, "cluster observation error confirming "+h.kind+" deletion; manual verification required")
			}
			return false
		}
		switch classifyObjectPresence(postObs, h.uid, h.creationID) {
		case presenceAbsent, presenceReplaced:
			if err := h.markClean(ctx); err != nil {
				s.logger.Error("mark sandbox resource cleaned failed", "sandbox_id", rec.ID, "resource", h.kind)
				return false
			}
			return true
		case presenceTamperedSameUID:
			s.flagUnresolved(ctx, rec, h.kind+" with recorded UID still exists after delete conflict without ownership labels; manual verification required")
			return false
		default:
			// Still present (e.g. finalizer / terminating / conflict with live same UID).
			if s.pastUnresolvedWindow(rec) {
				s.flagUnresolved(ctx, rec, h.kind+" deletion accepted or conflicted but object remains present; manual verification required")
			}
			return false
		}
	}

	if s.pastUnresolvedWindow(rec) {
		s.flagUnresolved(ctx, rec, h.kind+" deletion did not converge; manual verification required")
	}
	return false
}

// Mirror the persisted stage change before continuing cleanup in the same pass.
func (rec *Sandbox) resetCleanupWindow(now time.Time) {
	rec.UnresolvedSince = ""
	rec.UnresolvedDetail = ""
	rec.UpdatedAt = FormatTimestamp(now)
}

func (s *Service) pastUnresolvedWindow(rec Sandbox) bool {
	if rec.UnresolvedSince != "" {
		return true
	}
	ref, err := parseTimestamp(rec.UpdatedAt)
	if err != nil {
		return true
	}
	return !s.now().Before(ref.Add(s.unresolvedWindow))
}

func (s *Service) flagUnresolved(ctx context.Context, rec Sandbox, detail string) {
	changed, err := s.store.MarkSandboxUnresolved(ctx, rec.ID, detail, s.now())
	if err != nil {
		s.logger.Error("mark sandbox unresolved failed", "sandbox_id", rec.ID)
		return
	}
	if changed {
		// Sanitized operator-visible warning (no secrets, no Pod IP, no raw K8s error text).
		s.logger.Warn("sandbox cleanup requires manual verification",
			"sandbox_id", rec.ID,
			"caller_id", rec.CallerID,
			"state", rec.State,
			"pod_name", rec.PodName,
			"pod_op", rec.PodOp,
			"secret_name", rec.SecretName,
			"secret_op", rec.SecretOp,
			"detail", detail,
		)
	}
}

func classifyKubeletTermination(obs ObservedPod, deadlineAt time.Time, fallback string) string {
	if obs.TerminationReason == "OOMKilled" {
		return ReasonOOMKilled
	}
	if obs.ExitCode == daemonv1.ExitCodeDeadlineExceeded ||
		obs.PodReason == "DeadlineExceeded" ||
		(!obs.FinishedAt.IsZero() && !obs.FinishedAt.Before(deadlineAt)) {
		return ReasonDeadlineExceeded
	}
	return fallback
}

func mapStopReason(termReason string) string {
	switch termReason {
	case ReasonIdleTimeout:
		return daemonv1.StopReasonReclaimIdleFenced
	case ReasonDeadlineExceeded:
		return daemonv1.StopReasonDeadlineExceeded
	case ReasonWriteFenceTimeout:
		return daemonv1.StopReasonWriteFenceTimeout
	default:
		return daemonv1.StopReasonDeletedByCaller
	}
}
