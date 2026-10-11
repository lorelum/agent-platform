// Package environment implements environment registration and combination admission.
package environment

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/lorelum/agent-platform/internal/storage"
)

type AdmissionError struct {
	Code string
	Err  error
}

func (e *AdmissionError) Error() string { return fmt.Sprintf("%s: %v", e.Code, e.Err) }
func (e *AdmissionError) Unwrap() error { return e.Err }
func reject(code, msg string) error     { return &AdmissionError{Code: code, Err: errors.New(msg)} }

type Image struct {
	Reference    string
	OS           string
	Architecture string
}
type Registry interface {
	Inspect(context.Context, string) (Image, error)
}
type Probe interface {
	ProbeEnvironment(context.Context, string, string, string) error
}

type Service struct {
	store     *storage.Store
	registry  Registry
	probe     Probe
	namespace string
	prefixes  []string
	gate      chan struct{}
}

func New(store *storage.Store, registry Registry, probe Probe, namespace string, prefixes []string) *Service {
	return &Service{store: store, registry: registry, probe: probe, namespace: namespace, prefixes: prefixes, gate: make(chan struct{}, 1)}
}

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

func ValidatePrefixes(prefixes []string) error {
	if len(prefixes) == 0 {
		return errors.New("environment registry prefixes are required")
	}
	for _, p := range prefixes {
		if path.Clean(strings.TrimSuffix(p, "/")) != strings.TrimSuffix(p, "/") || !strings.HasSuffix(p, "/") || strings.ContainsAny(p, "@?#\\ \t\n\r") || strings.Contains(p, "://") {
			return fmt.Errorf("invalid registry prefix %q: require registry/repository/", p)
		}
		repo, err := name.NewRepository(p+"prefix-check", name.StrictValidation)
		if err != nil || repo.Name() != p+"prefix-check" {
			return fmt.Errorf("invalid registry prefix %q", p)
		}
	}
	return nil
}

func (s *Service) validate(e storage.Environment) error {
	if !namePattern.MatchString(e.Name) {
		return reject("INVALID_ARGUMENT", "invalid environment name")
	}
	ref, err := name.NewDigest(e.Image, name.StrictValidation)
	if err != nil || path.Clean(ref.Context().Name()) != ref.Context().Name() || ref.Name() != e.Image || !strings.HasPrefix(ref.DigestStr(), "sha256:") {
		return reject("INVALID_ARGUMENT", "environment image must be a canonical SHA-256 digest reference")
	}
	allowed := false
	for _, prefix := range s.prefixes {
		if strings.HasPrefix(ref.Context().Name(), prefix) {
			allowed = true
			break
		}
	}
	if !allowed {
		return reject("ENVIRONMENT_REGISTRY_DENIED", "image is outside the allowed registry prefixes")
	}
	for i, m := range e.Dependencies {
		if !path.IsAbs(m.From) || path.Clean(m.From) != m.From || strings.ContainsRune(m.From, 0) || m.To == "" || m.To == "." || path.IsAbs(m.To) || path.Clean(m.To) != m.To || m.To == ".." || strings.HasPrefix(m.To, "../") || strings.ContainsRune(m.To, 0) {
			return reject("INVALID_ARGUMENT", "invalid dependency mapping")
		}
		for _, prev := range e.Dependencies[:i] {
			if prev.To == m.To || strings.HasPrefix(prev.To, m.To+"/") || strings.HasPrefix(m.To, prev.To+"/") {
				return reject("INVALID_ARGUMENT", "dependency targets overlap")
			}
		}
	}
	return nil
}

func (s *Service) RuntimeImage(ctx context.Context) (string, error) {
	image, err := s.store.GetFrameworkImage(ctx, "pi")
	if errors.Is(err, storage.ErrNotFound) {
		return "", reject("ENVIRONMENT_ADMISSION_UNAVAILABLE", "pi runtime image is not configured")
	}
	if err != nil {
		return "", err
	}
	resolved, err := s.registry.Inspect(ctx, image.Repository+":"+image.Tag)
	if err != nil {
		return "", &AdmissionError{Code: "ENVIRONMENT_REGISTRY_UNAVAILABLE", Err: err}
	}
	if resolved.OS != "linux" || resolved.Architecture != "amd64" {
		return "", reject("ENVIRONMENT_PLATFORM_UNSUPPORTED", "runtime platform must be linux/amd64")
	}
	return resolved.Reference, nil
}

func (s *Service) Register(ctx context.Context, e storage.Environment, force bool) (storage.Environment, error) {
	if e.Dependencies == nil {
		e.Dependencies = []storage.DependencyMapping{}
	}
	if force {
		if !namePattern.MatchString(e.Name) {
			return storage.Environment{}, reject("INVALID_ARGUMENT", "invalid environment name")
		}
	} else if err := s.validate(e); err != nil {
		return storage.Environment{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	// Only one expensive admission runs at a time; cancellation also bounds queueing.
	select {
	case s.gate <- struct{}{}:
		defer func() { <-s.gate }()
	case <-ctx.Done():
		return storage.Environment{}, ctx.Err()
	}
	if force {
		current, err := s.store.GetEnvironment(ctx, e.Name)
		if err != nil {
			return storage.Environment{}, err
		}
		e = current
		if err := s.validate(e); err != nil {
			return storage.Environment{}, err
		}
	}
	runtimeImage, err := s.RuntimeImage(ctx)
	if err != nil {
		return storage.Environment{}, err
	}
	if !force {
		current, err := s.store.GetEnvironment(ctx, e.Name)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return storage.Environment{}, err
		}
		if err == nil && current.Image == e.Image && slices.Equal(current.Dependencies, e.Dependencies) {
			admitted, err := s.store.GetEnvironmentAdmission(ctx, e.Image, runtimeImage)
			if err == nil && admitted.Passed {
				return current, nil
			}
			if err != nil && !errors.Is(err, storage.ErrNotFound) {
				return storage.Environment{}, err
			}
		}
	}
	image, err := s.registry.Inspect(ctx, e.Image)
	if err != nil {
		return storage.Environment{}, &AdmissionError{Code: "ENVIRONMENT_REGISTRY_UNAVAILABLE", Err: err}
	}
	if image.OS != "linux" || image.Architecture != "amd64" {
		err = reject("ENVIRONMENT_PLATFORM_UNSUPPORTED", "environment platform must be linux/amd64")
	} else {
		err = s.probe.ProbeEnvironment(ctx, s.namespace, e.Image, runtimeImage)
	}
	a := storage.EnvironmentAdmission{Image: e.Image, RuntimeImage: runtimeImage, Passed: err == nil}
	if err != nil {
		var rejected *AdmissionError
		if errors.As(err, &rejected) {
			a.Reason = rejected.Code
		} else {
			a.Reason = "ENVIRONMENT_ADMISSION_FAILED"
		}
	}
	// Persist the probe outcome even if the client disconnected during cleanup.
	saveCtx, saveCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer saveCancel()
	if saveErr := s.store.SaveEnvironmentAdmission(saveCtx, e, a); saveErr != nil {
		return storage.Environment{}, fmt.Errorf("save environment result (%s): %w", a.Reason, saveErr)
	}
	if err != nil {
		return storage.Environment{}, err
	}
	return s.store.GetEnvironment(ctx, e.Name)
}

// Resolve is the admission guard for execution acceptance. The returned value is
// a snapshot: later name/runtime updates cannot mutate the accepted digests.
func (s *Service) Resolve(ctx context.Context, name string) (storage.Environment, string, error) {
	e, err := s.store.GetEnvironment(ctx, name)
	if err != nil {
		return e, "", err
	}
	runtimeImage, err := s.RuntimeImage(ctx)
	if err != nil {
		return e, "", err
	}
	admission, err := s.store.GetEnvironmentAdmission(ctx, e.Image, runtimeImage)
	if errors.Is(err, storage.ErrNotFound) || err == nil && !admission.Passed {
		return e, "", reject("ENVIRONMENT_NOT_ADMITTED", "environment/runtime combination has not passed admission")
	}
	if err != nil {
		return e, "", err
	}
	return e, runtimeImage, nil
}
