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
