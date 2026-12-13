// Package agentconfig owns Codex configuration sources and OMP profiles and
// application facts. Service, Profile, Snapshot and New are OMP-specific;
// CodexService and NewCodexService retain the separate Codex model.
// The OMP service mutex keeps profile text and credentials one write unit, so
// accepted instance snapshots reference exact models.yml content. No controller
// or background loop is involved (ADR 0033).
package agentconfig

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/lorelum/agent-platform/internal/controlplane/native/omp"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

var (
	// ErrSecretsUnavailable means no cluster Secret backend is configured.
	ErrSecretsUnavailable = errors.New("ompconfig: credential storage unavailable")
	// ErrConfigInUse means a referenced profile cannot be deleted.
	ErrConfigInUse = errors.New("ompconfig: configuration is referenced by a container")
)

type Store interface {
	GetOMPConfig(context.Context, string) (OMPConfig, error)
	ListOMPConfigs(context.Context) ([]OMPConfig, error)
	CreateOMPConfig(context.Context, *OMPConfig) error
	UpdateOMPConfig(context.Context, *OMPConfig) error
	DeleteOMPConfig(context.Context, string) error
}
type Secrets interface {
	GetProfileSecrets(context.Context, string) (map[string]string, error)
	PutProfileSecrets(context.Context, string, map[string]string) error
	DeleteProfileSecrets(context.Context, string) error
	EnsureInstanceModels(context.Context, string, []byte) (bool, error)
	WriteInstanceModels(context.Context, string, []byte) error
	ReadInstanceModels(context.Context, string) ([]byte, error)
	DeleteInstanceModels(context.Context, string) error
}

// Service owns OMP profile CRUD, redaction and exact snapshot resolution.
type Service struct {
	store   Store
	secrets Secrets
	mu      sync.Mutex
}

func New(store Store, secrets Secrets) *Service {
	return &Service{store: store, secrets: secrets}
}

// Profile is the HTTP-facing masked view.
type Profile struct {
	ID         string
	Name       string
	ConfigYAML string
	ModelsYAML string
	Version    int64
	UpdatedAt  string
}

// Snapshot is the exact accepted content for one instance.
type Snapshot struct {
	ConfigID       string
	Version        int64
	ConfigYAML     string
	ModelsYAML     string
	ConfigSHA256   string
	ModelsSHA256   string
	RealModelsYAML []byte
}

type WriteRequest struct {
	ID         string
	Name       string
	ConfigYAML string
	ModelsYAML string
}

func (s *Service) requireSecrets() error {
	if s == nil || s.secrets == nil {
		return ErrSecretsUnavailable
	}
	return nil
}

// NewID generates the default profile identifier.
func NewID() (string, error) {
	var raw [6]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("ompconfig: generate id: %w", err)
	}
	return "omp-" + hex.EncodeToString(raw[:]), nil
}

func (s *Service) Create(ctx context.Context, req WriteRequest) (Profile, error) {
	if s == nil || s.store == nil {
		return Profile{}, ErrSecretsUnavailable
	}
	id := strings.TrimSpace(req.ID)
	if id == "" {
		generated, err := NewID()
		if err != nil {
			return Profile{}, err
		}
		id = generated
	}
	if err := ValidateOMPConfigID(id); err != nil {
		return Profile{}, err
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return Profile{}, fmt.Errorf("%w: name is required", apperr.ErrInvalid)
	}
	maskedConfig, err := validateConfig(req.ConfigYAML)
	if err != nil {
		return Profile{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.store.GetOMPConfig(ctx, id); err == nil {
		return Profile{}, fmt.Errorf("%w: OMP config %s already exists", apperr.ErrConflict, id)
	} else if !errors.Is(err, apperr.ErrNotFound) {
		return Profile{}, err
	}
	maskedModels, values, err := omp.MergeModelsYAML(req.ModelsYAML, nil)
	if err != nil {
		return Profile{}, err
	}
	if err := s.requireSecrets(); err != nil && len(values) > 0 {
		return Profile{}, err
	}
	if err := s.putSecretValues(ctx, id, values); err != nil {
		return Profile{}, err
	}
	profile := &OMPConfig{ID: id, Name: name, ConfigYAML: maskedConfig, ModelsYAML: maskedModels}
	if err := s.store.CreateOMPConfig(ctx, profile); err != nil {
		// The Secret name derives from this fresh id; remove only what this call wrote.
		if rollbackErr := s.deleteSecretValues(ctx, id); rollbackErr != nil {
			return Profile{}, errors.Join(err, fmt.Errorf("ompconfig: clean up credentials after failed create: %w", rollbackErr))
		}
		return Profile{}, err
	}
	return viewOf(*profile), nil
}

func (s *Service) Update(ctx context.Context, id string, req WriteRequest) (Profile, error) {
	if s == nil || s.store == nil {
		return Profile{}, ErrSecretsUnavailable
	}
	if err := ValidateOMPConfigID(id); err != nil {
		return Profile{}, err
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return Profile{}, fmt.Errorf("%w: name is required", apperr.ErrInvalid)
	}
	maskedConfig, err := validateConfig(req.ConfigYAML)
	if err != nil {
		return Profile{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.store.GetOMPConfig(ctx, id)
	if err != nil {
		return Profile{}, err
	}
	var previous map[string]string
	if s.secrets != nil {
		previous, err = s.secrets.GetProfileSecrets(ctx, id)
		if err != nil {
			return Profile{}, err
		}
	}
	maskedModels, values, err := omp.MergeModelsYAML(req.ModelsYAML, previous)
	if err != nil {
		return Profile{}, err
	}
	if err := s.requireSecrets(); err != nil && len(values) > 0 {
		return Profile{}, err
	}
	if err := s.putSecretValues(ctx, id, values); err != nil {
		return Profile{}, err
	}
	updated := current
	updated.Name = name
	updated.ConfigYAML = maskedConfig
	updated.ModelsYAML = maskedModels
	if err := s.store.UpdateOMPConfig(ctx, &updated); err != nil {
		if rollbackErr := s.putSecretValues(ctx, id, previous); rollbackErr != nil {
			return Profile{}, errors.Join(err, fmt.Errorf("ompconfig: restore credentials after failed update: %w", rollbackErr))
		}
		return Profile{}, err
	}
	return viewOf(updated), nil
}

// Get returns masked content, or exact content when includeCredentials is set.
func (s *Service) Get(ctx context.Context, id string, includeCredentials bool) (Profile, error) {
	if s == nil || s.store == nil {
		return Profile{}, ErrSecretsUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	profile, err := s.store.GetOMPConfig(ctx, id)
	if err != nil {
		return Profile{}, err
	}
	view := viewOf(profile)
	if !includeCredentials {
		return view, nil
	}
	exact, err := s.renderLocked(ctx, profile)
	if err != nil {
		return Profile{}, err
	}
	view.ModelsYAML = exact
	return view, nil
}

func (s *Service) List(ctx context.Context) ([]Profile, error) {
	if s == nil || s.store == nil {
		return nil, ErrSecretsUnavailable
	}
	profiles, err := s.store.ListOMPConfigs(ctx)
	if err != nil {
		return nil, err
	}
	views := make([]Profile, 0, len(profiles))
	for _, profile := range profiles {
		views = append(views, viewOf(profile))
	}
	return views, nil
}

// Delete checks references by deleting the DB row before touching the Secret.
// An absent row permits orphan cleanup; an entirely absent profile stays NotFound.
func (s *Service) Delete(ctx context.Context, id string) error {
	if s == nil || s.store == nil {
		return ErrSecretsUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.store.DeleteOMPConfig(ctx, id)
	if errors.Is(err, apperr.ErrNotFound) && s.secrets != nil {
		values, secretErr := s.secrets.GetProfileSecrets(ctx, id)
		if secretErr != nil {
			return fmt.Errorf("ompconfig: inspect remaining profile credentials: %w", secretErr)
		}
		if len(values) > 0 {
			err = nil
		}
	}
	if err != nil {
		if errors.Is(err, apperr.ErrConflict) {
			return fmt.Errorf("%w: %v", ErrConfigInUse, err)
		}
		return err
	}
	if err := s.deleteSecretValues(ctx, id); err != nil {
		return fmt.Errorf("ompconfig: delete profile credentials: %w", err)
	}
	return nil
}

// Resolve fixes the exact accepted content and credentials for an instance.
func (s *Service) Resolve(ctx context.Context, id string) (Snapshot, error) {
	if s == nil || s.store == nil {
		return Snapshot{}, ErrSecretsUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	profile, err := s.store.GetOMPConfig(ctx, id)
	if err != nil {
		return Snapshot{}, err
	}
	exact, err := s.renderLocked(ctx, profile)
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{
		ConfigID:       profile.ID,
		Version:        profile.Version,
		ConfigYAML:     profile.ConfigYAML,
		ModelsYAML:     profile.ModelsYAML,
		ConfigSHA256:   HashOMPContent([]byte(profile.ConfigYAML)),
		ModelsSHA256:   HashOMPContent([]byte(exact)),
		RealModelsYAML: []byte(exact),
	}, nil
}

func (s *Service) EnsureInstanceModels(ctx context.Context, containerID string, data []byte) (bool, error) {
	if err := s.requireSecrets(); err != nil {
		return false, err
	}
	return s.secrets.EnsureInstanceModels(ctx, containerID, data)
}

func (s *Service) WriteInstanceModels(ctx context.Context, containerID string, data []byte) error {
	if err := s.requireSecrets(); err != nil {
		return err
	}
	return s.secrets.WriteInstanceModels(ctx, containerID, data)
}

func (s *Service) ReadInstanceModels(ctx context.Context, containerID string) ([]byte, error) {
	if err := s.requireSecrets(); err != nil {
		return nil, err
	}
	return s.secrets.ReadInstanceModels(ctx, containerID)
}

func (s *Service) DeleteInstanceModels(ctx context.Context, containerID string) error {
	if err := s.requireSecrets(); err != nil {
		return err
	}
	return s.secrets.DeleteInstanceModels(ctx, containerID)
}

func (s *Service) renderLocked(ctx context.Context, profile OMPConfig) (string, error) {
	if s.secrets == nil {
		return omp.RenderModelsYAML(profile.ModelsYAML, map[string]string{})
	}
	values, err := s.secrets.GetProfileSecrets(ctx, profile.ID)
	if err != nil {
		return "", err
	}
	return omp.RenderModelsYAML(profile.ModelsYAML, values)
}

func (s *Service) putSecretValues(ctx context.Context, id string, values map[string]string) error {
	if s.secrets == nil {
		if len(values) > 0 {
			return ErrSecretsUnavailable
		}
		return nil
	}
	return s.secrets.PutProfileSecrets(ctx, id, values)
}

func (s *Service) deleteSecretValues(ctx context.Context, id string) error {
	if s.secrets == nil {
		return nil
	}
	return s.secrets.DeleteProfileSecrets(ctx, id)
}

func validateConfig(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%w: config.yml is empty", omp.ErrInvalid)
	}
	if err := omp.ValidateConfigYAML(raw); err != nil {
		return "", err
	}
	return raw, nil
}

func viewOf(profile OMPConfig) Profile {
	return Profile{
		ID:         profile.ID,
		Name:       profile.Name,
		ConfigYAML: profile.ConfigYAML,
		ModelsYAML: profile.ModelsYAML,
		Version:    profile.Version,
		UpdatedAt:  profile.UpdatedAt,
	}
}
