package skills

import (
	_ "embed"
	"fmt"
	"slices"

	"github.com/lorelum/agent-platform/internal/apperr"
)

const WorkerOrchestrationTemplateID = "builtin-paseo-worker-orchestration"

const workerOrchestrationDirectory = "paseo-worker-orchestration"

//go:embed builtin/paseo-worker-orchestration/SKILL.md
var workerOrchestrationSkill []byte

func WorkerOrchestrationTemplate() SkillTemplate {
	return SkillTemplate{
		ID: WorkerOrchestrationTemplateID, Name: "Paseo Worker 编排", Revision: 1,
		Members: []string{workerOrchestrationDirectory},
	}
}

func resolveWorkerOrchestration() (SkillSnapshot, error) {
	files := []File{{Path: "SKILL.md", Mode: 0o644, Data: workerOrchestrationSkill}}
	template := WorkerOrchestrationTemplate()
	content, digest, err := Pack([]Content{{Directory: workerOrchestrationDirectory, Files: files}})
	if err != nil {
		return SkillSnapshot{}, err
	}
	return SkillSnapshot{
		TemplateID: template.ID, TemplateRevision: template.Revision, Package: content, Digest: digest,
		Members: []SkillMember{{ID: workerOrchestrationDirectory, Revision: template.Revision, Directory: workerOrchestrationDirectory, Digest: Hash(workerOrchestrationSkill)}},
	}, nil
}

// ValidateWorkerOrchestration checks the compiled-in content at acceptance time.
func ValidateWorkerOrchestration(snapshot SkillSnapshot) error {
	current, err := resolveWorkerOrchestration()
	if err != nil {
		return err
	}
	if snapshot.TemplateID != current.TemplateID || snapshot.TemplateRevision != current.TemplateRevision ||
		snapshot.Digest != current.Digest || snapshot.Package != current.Package || !slices.Equal(snapshot.Members, current.Members) {
		return fmt.Errorf("built-in skill changed; confirm again: %w", apperr.ErrConflict)
	}
	return nil
}
