package httpapi

import (
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
)

// Expose current delivery and refresh evidence without returning stored content.
type injectionOperation struct {
	ID           string             `json:"id"`
	Status       string             `json:"status"`
	Reason       string             `json:"reason,omitempty"`
	Reload       bool               `json:"reload"`
	File         string             `json:"file,omitempty"`
	Items        []skillFileSummary `json:"items,omitempty"`
	ReloadStatus string             `json:"reloadStatus,omitempty"`
}

type skillFileSummary struct {
	Directory string `json:"directory"`
	Status    string `json:"status"`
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
	result := &injectionOperation{ID: op.ID, Status: op.Status, Reason: op.Reason, Reload: op.Reload}
	if len(op.Items) > 0 {
		result.Items = make([]skillFileSummary, len(op.Items))
		for i, item := range op.Items {
			result.Items[i] = skillFileSummary{Directory: item.Directory, Status: item.Status}
		}
	}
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
			result.ReloadStatus = confirmedReloadStatus(op.ReloadStatus)
			result.Status = mergeReloadStatus(result.Status, result.ReloadStatus)
			if result.Status != "completed" {
				result.Reason = "file-or-reload-failed-or-unconfirmed"
			}
		}
	}
	return result
}

func instructionOperationSummary(op instructions.InstructionOperation) injectionOperation {
	result := injectionOperation{ID: op.ID, Status: op.Status, Reason: op.Reason, File: op.File, Reload: op.Reload}
	if op.Status == "completed" && op.Reload {
		result.ReloadStatus = confirmedReloadStatus(op.ReloadStatus)
		result.Status = result.ReloadStatus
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
	status := state.Operation.Status
	if status != "accepted" && status != "dispatched" {
		status = state.Operation.File
		if status != "succeeded" && status != "failed" {
			status = "unknown"
		}
	}
	result.Instruction = &instructionFileSummary{Name: name, Status: status}
	return result
}
