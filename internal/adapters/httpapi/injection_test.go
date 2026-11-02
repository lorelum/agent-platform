package httpapi

import (
	"testing"

	"github.com/lorelum/agent-platform/internal/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/assembly/skills"
)

func TestInjectionSummaryWaitsForReload(t *testing.T) {
	for _, tc := range []struct{ name, reload, want string }{
		{"complete", "completed", "completed"},
		{"session failure", "partial", "partial"},
		{"unconfirmed", "unknown", "unknown"},
		{"missing result", "", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instruction := instructionOperationSummary(instructions.InstructionOperation{ID: "instructions-current", Status: "completed", Reload: true, ReloadStatus: tc.reload})
			skill := skillOperationSummary(&skills.SkillOperation{ID: "skills-current", Status: "completed", Reload: true, ReloadStatus: tc.reload})
			if instruction.Status != tc.want || skill.Status != tc.want {
				t.Fatalf("file success masked Reload result: instruction=%+v skills=%+v", instruction, skill)
			}
		})
	}
	pending := skillOperationSummary(&skills.SkillOperation{ID: "current", Status: "dispatched", Reload: true})
	if pending.Status != "dispatched" {
		t.Fatalf("in-flight operation lost: %+v", pending)
	}
	files := skillOperationSummary(&skills.SkillOperation{ID: "current", Status: "partial", Reload: true})
	if files.Status != "partial" {
		t.Fatalf("partial file failure lost: %+v", files)
	}
}

func TestInstructionCurrentFileStateDoesNotExposeReloadOrClearedEntries(t *testing.T) {
	state := instructions.ContainerInstruction{Agent: "omp", Name: "omp2", Operation: instructions.InstructionOperation{ID: "current", Status: "completed", File: "succeeded", Reload: true, ReloadStatus: "partial"}}
	current := instructionStateSummary(state)
	if current.Status != "partial" || current.Instruction == nil || current.Instruction.Name != "omp2" || current.Instruction.Status != "failed" {
		t.Fatalf("Reload failure masked by file write: %+v", current)
	}
	state.Operation.Clear = true
	if cleared := instructionStateSummary(state); cleared.Instruction != nil || cleared.ID != "current" {
		t.Fatalf("cleared entry displayed or operation result lost: %+v", cleared)
	}
	if absent := instructionStateSummary(instructions.ContainerInstruction{Agent: "codex"}); absent.Instruction != nil {
		t.Fatalf("unconfigured instruction displayed: %+v", absent)
	}
	state.Operation.Clear = false
	state.Operation.Status, state.Operation.File = "unknown", "unknown"
	if uncertain := instructionStateSummary(state); uncertain.Instruction == nil || uncertain.Instruction.Status != "unknown" {
		t.Fatalf("unconfirmed file shown as injected: %+v", uncertain)
	}
}
