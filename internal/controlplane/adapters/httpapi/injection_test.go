package httpapi

import (
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
)

func TestInjectionSummaryWaitsForReload(t *testing.T) {
	for _, tc := range []struct{ name, reload, want string }{
		{"complete", "completed", "completed"},
		{"session failure", "partial", "partial"},
		{"unconfirmed", "unknown", "unknown"},
		{"missing result", "", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instruction := instructionOperationSummary(instructions.InstructionOperation{ID: "instructions-current", Status: "completed", File: "succeeded", Reload: true, ReloadStatus: tc.reload})
			skill := skillOperationSummary(&skills.SkillOperation{ID: "skills-current", Status: "completed", Reload: true, ReloadStatus: tc.reload,
				Items: []skills.SkillOutcome{{Directory: "review", Status: "succeeded"}}})
			if instruction.Status != tc.want || instruction.ReloadStatus != tc.want || instruction.File != "succeeded" {
				t.Fatalf("instruction delivery and refresh must be reported independently: %+v", instruction)
			}
			if skill.Status != tc.want || skill.ReloadStatus != tc.want || len(skill.Items) != 1 || skill.Items[0] != (skillFileSummary{Directory: "review", Status: "succeeded"}) {
				t.Fatalf("skills delivery and refresh must be reported independently: %+v", skill)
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

func TestInstructionCurrentFileStatePreservesDeliveryAndHidesClearedEntry(t *testing.T) {
	state := instructions.ContainerInstruction{Agent: "omp", Name: "omp2", Operation: instructions.InstructionOperation{ID: "current", Status: "completed", File: "succeeded", Reload: true, ReloadStatus: "partial"}}
	current := instructionStateSummary(state)
	if current.Status != "partial" || current.ReloadStatus != "partial" || current.Instruction == nil || current.Instruction.Name != "omp2" || current.Instruction.Status != "succeeded" {
		t.Fatalf("file delivery and partial refresh must be reported independently: %+v", current)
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
