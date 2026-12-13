package environment

import (
	"fmt"
	apperr "github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/support/workerimage"
)

type DependencyMapping struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type Environment struct {
	Name         string              `json:"name"`
	Image        string              `json:"image"`
	Dependencies []DependencyMapping `json:"dependencies"`
	UpdatedAt    string              `json:"updatedAt"`
}

type EnvironmentAdmission struct {
	Image        string `json:"image"`
	RuntimeImage string `json:"runtimeImage"`
	Passed       bool   `json:"passed"`
	Reason       string `json:"reason"`
	CheckedAt    string `json:"checkedAt"`
}

// FrameworkImage supplies execution runtime admission, not resident rollout.
type FrameworkImage struct {
	Framework  string `json:"framework"`
	Repository string `json:"repository"`
	Tag        string `json:"tag"`
	UpdatedAt  string `json:"updatedAt"`
}

func ValidateFrameworkImage(image *FrameworkImage) error {
	if image == nil {
		return fmt.Errorf("nil framework image: %w", apperr.ErrInvalid)
	}
	if image.Framework != "pi" {
		return fmt.Errorf("framework image mapping is supported only for pi execution: %w", apperr.ErrInvalid)
	}
	if err := ValidateFrameworkImageValues(*image); err != nil {
		return fmt.Errorf("framework image: %w: %w", apperr.ErrInvalid, err)
	}
	return nil
}

// Read-time corruption is a dependency failure, not an invalid client argument.
// Keep the workerimage sentinel without the storage write-admission ErrInvalid.
func ValidateFrameworkImageValues(image FrameworkImage) error {
	if err := workerimage.ValidateFramework(image.Framework); err != nil {
		return err
	}
	return workerimage.Validate(image.Repository, image.Tag)
}
