package httpapi

import (
	"github.com/lorelum/agent-platform/internal/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/assembly/skills"
)

// Only the current operation summary is public; durable write and reload evidence
// remains owned by the assembly domains for recovery and result validation.
type injectionOperation struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

func mergeReloadStatus(left, right string) string {
	if left == "partial" || right == "partial" {
		return "partial"
	}
	if left == "unknown" || right == "unknown" {
		return "unknown"
	}
	return "completed"
}

func confirmedReloadStatus(status string) string {
	if status == "completed" || status == "partial" {
		return status
	}
	return "unknown"
}

func skillOperationSummary(op *skills.SkillOperation) *injectionOperation {
	if op == nil {
		return nil
	}
	result := &injectionOperation{ID: op.ID, Status: op.Status, Reason: op.Reason}
	if op.Status == "completed" || op.Status == "partial" {
		failed, unknown := false, false
		for _, item := range op.Items {
			failed = failed || item.Status == "failed"
			unknown = unknown || item.Status == "unknown"
		}
		if unknown && !failed {
			result.Status = "unknown"
		}
		if op.Reload {
			result.Status = mergeReloadStatus(result.Status, confirmedReloadStatus(op.ReloadStatus))
			if result.Status != "completed" {
				result.Reason = "file-or-reload-failed-or-unconfirmed"
			}
		}
	}
	return result
}

func instructionOperationSummary(op instructions.InstructionOperation) injectionOperation {
	result := injectionOperation{ID: op.ID, Status: op.Status, Reason: op.Reason}
	if op.Status == "completed" && op.Reload {
		result.Status = confirmedReloadStatus(op.ReloadStatus)
		if result.Status != "completed" {
			result.Reason = "reload-failed-or-unconfirmed"
		}
	}
	return result
}

type instructionFileSummary struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

type workerInstructionState struct {
	injectionOperation
	Agent       string                  `json:"agent"`
	Instruction *instructionFileSummary `json:"instruction,omitempty"`
}

func instructionStateSummary(state instructions.ContainerInstruction) workerInstructionState {
	result := workerInstructionState{injectionOperation: instructionOperationSummary(state.Operation), Agent: state.Agent}
	name := state.Name
	if name == "" && state.Snapshot != nil {
		name = state.Snapshot.Name
	}
	if name == "" || state.Operation.Clear && state.Operation.File == "succeeded" {
		return result
	}
	status := result.Status
	switch status {
	case "completed":
		status = "succeeded"
	case "partial":
		status = "failed"
	case "accepted", "dispatched", "failed", "unknown":
	default:
		status = "unknown"
	}
	result.Instruction = &instructionFileSummary{Name: name, Status: status}
	return result
}
