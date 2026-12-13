package environment

import "context"

// Repository persists task environment admission and reads its fixed runtime mapping.
// Saving a failed admission must not replace the registered environment.
type Repository interface {
	GetFrameworkImage(context.Context, string) (FrameworkImage, error)
	GetEnvironment(context.Context, string) (Environment, error)
	GetEnvironmentAdmission(context.Context, string, string) (EnvironmentAdmission, error)
	SaveEnvironmentAdmission(context.Context, Environment, EnvironmentAdmission) error
}
