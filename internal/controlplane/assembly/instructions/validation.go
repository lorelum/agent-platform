package instructions

import (
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

func ValidateSnapshot(snapshot *Instruction, current Instruction, found bool) error {
	if snapshot == nil {
		return nil
	}
	if !found || current != *snapshot {
		return fmt.Errorf("instruction changed; confirm again: %w", apperr.ErrConflict)
	}
	return nil
}

func ValidateAcceptance(stateRevision, expectedRevision, runtimeRevision, expectedRuntimeRevision int64, status string) error {
	if stateRevision != expectedRevision || runtimeRevision != expectedRuntimeRevision || status != "running" {
		return apperr.ErrConflict
	}
	return nil
}
