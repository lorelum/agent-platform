package sandbox

import "context"

// ---- Unified identity & absence arbitration ----

type objectPresence int

const (
	// presenceAbsent: authoritative 404 when an original UID is already recorded (proves original gone).
	presenceAbsent objectPresence = iota
	// presenceUnknownAbsent: 404 when no UID is recorded (NEVER proves late create impossible).
	presenceUnknownAbsent
	// presenceReplaced: object exists with a non-empty DIFFERENT UID than recorded (proves original gone; never touch substitute).
	presenceReplaced
	// presenceOwnedMatch: object exists with matching ownership labels, creationID, and (if recorded) exact UID.
	presenceOwnedMatch
	// presenceTamperedSameUID: object with the SAME recorded UID still exists, but labels or creationID were altered/dropped (NEVER delete, NEVER treat as gone).
	presenceTamperedSameUID
	// presenceForeignUnknown: object exists while our UID is unknown, and lacks our ownership labels or creationID (NEVER claim, NEVER delete).
	presenceForeignUnknown
	// presenceInvalidObservation: object exists with empty UID (defensive fail-closed).
	presenceInvalidObservation
)

type objectObservation struct {
	Exists     bool
	Deleting   bool
	UID        string
	Owned      bool
	CreationID string
}

func classifyObjectPresence(obs objectObservation, expectedUID, expectedCreationID string) objectPresence {
	if !obs.Exists {
		if expectedUID != "" {
			return presenceAbsent
		}
		return presenceUnknownAbsent
	}
	if obs.UID == "" {
		return presenceInvalidObservation
	}
	if expectedUID != "" {
		if obs.UID != expectedUID {
			return presenceReplaced
		}
		if obs.Owned && obs.CreationID == expectedCreationID {
			return presenceOwnedMatch
		}
		return presenceTamperedSameUID
	}
	if obs.Owned && obs.CreationID == expectedCreationID {
		return presenceOwnedMatch
	}
	return presenceForeignUnknown
}

// resourceHandle abstracts the shared Secret/Pod identity, outcome recording,
// observation, and UID-preconditioned cleanup operations without creating a second controller.
type resourceHandle struct {
	kind       string // "Secret" or "Pod"
	op         string
	uid        string
	cleaned    bool
	creationID string
	get        func(context.Context) (objectObservation, error)
	del        func(context.Context, string) DeleteResult
	recordOp   func(context.Context, string, string, bool) error
	markClean  func(context.Context) error
}

func (s *Service) secretHandle(rec Sandbox, forCleanup bool) resourceHandle {
	getFn := s.runtime.GetSecret
	if forCleanup {
		getFn = s.runtime.GetSecretForCleanup
	}
	return resourceHandle{
		kind:       "Secret",
		op:         rec.SecretOp,
		uid:        rec.SecretUID,
		cleaned:    rec.SecretCleaned,
		creationID: rec.CreationID,
		get: func(ctx context.Context) (objectObservation, error) {
			obs, err := getFn(ctx, rec.ID)
			return objectObservation{Exists: obs.Exists, UID: obs.UID, Owned: obs.Owned, CreationID: obs.CreationID}, err
		},
		del: func(ctx context.Context, uid string) DeleteResult {
			return s.runtime.DeleteSecret(ctx, rec.ID, uid)
		},
		recordOp: func(ctx context.Context, op, uid string, cleaned bool) error {
			return s.store.RecordSecretOutcome(ctx, rec.ID, op, uid, cleaned, s.now())
		},
		markClean: func(ctx context.Context) error {
			return s.store.MarkSandboxSecretCleaned(ctx, rec.ID, s.now())
		},
	}
}

func (s *Service) podHandle(rec Sandbox, forCleanup bool) resourceHandle {
	getFn := s.runtime.GetPod
	if forCleanup {
		getFn = s.runtime.GetPodForCleanup
	}
	return resourceHandle{
		kind:       "Pod",
		op:         rec.PodOp,
		uid:        rec.PodUID,
		cleaned:    rec.PodCleaned,
		creationID: rec.CreationID,
		get: func(ctx context.Context) (objectObservation, error) {
			obs, err := getFn(ctx, rec.ID)
			return objectObservation{Exists: obs.Exists, Deleting: obs.Deleting, UID: obs.UID, Owned: obs.Owned, CreationID: obs.CreationID}, err
		},
		del: func(ctx context.Context, uid string) DeleteResult {
			return s.runtime.DeletePod(ctx, rec.ID, uid)
		},
		recordOp: func(ctx context.Context, op, uid string, cleaned bool) error {
			return s.store.RecordPodOutcome(ctx, rec.ID, op, uid, cleaned, s.now())
		},
		markClean: func(ctx context.Context) error {
			return s.store.MarkSandboxPodCleaned(ctx, rec.ID, s.now())
		},
	}
}
