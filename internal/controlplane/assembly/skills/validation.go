package skills

import (
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

func CheckTemplateDirectory(seen map[string]bool, directory string) error {
	if seen[directory] {
		return fmt.Errorf("duplicate target directory: %w", apperr.ErrInvalid)
	}
	seen[directory] = true
	return nil
}

func ValidateSnapshotTemplate(snapshot SkillSnapshot, template SkillTemplate) error {
	if template.Revision != snapshot.TemplateRevision || len(template.Members) != len(snapshot.Members) {
		return fmt.Errorf("template changed; confirm again: %w", apperr.ErrConflict)
	}
	return nil
}

func ValidateSnapshotMember(expectedID string, snapshot SkillMember, current Skill) error {
	if expectedID != snapshot.ID || current.ID != snapshot.ID || current.Revision != snapshot.Revision || current.Digest != snapshot.Digest || current.Directory != snapshot.Directory {
		return fmt.Errorf("skill changed; confirm again: %w", apperr.ErrConflict)
	}
	return nil
}
