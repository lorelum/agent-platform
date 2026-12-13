// Package connections owns named github.com connections and browser authorization.
// Controlplane coordinates worker selection; adapters project shared Secrets.
package connections

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

type GitHubConfig struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	AccountID  int64  `json:"accountId"`
	Login      string `json:"login"`
	SecretName string `json:"secretName"`
}

const Version = "2.97.0"

var ErrUnavailable = errors.New("GitHub credential storage unavailable")
var ErrSaveUnknown = errors.New("GitHub credential save result unconfirmed")
var ErrLoginCleanup = errors.New("GitHub temporary login cleanup failed")

// Only OAuth Secrets are readable. Legacy PAT cleanup is a one-way cutover.
type Secrets interface {
	ReadGitHubToken(context.Context, string) ([]byte, error)
	WriteGitHubToken(context.Context, string, []byte) error
	DeleteGitHubToken(context.Context, string) error
	RetireGitHubPATs(context.Context) error
}
type Store interface {
	CreateGitHubConfig(context.Context, GitHubConfig) error
	ListGitHubConfigs(context.Context) ([]GitHubConfig, error)
	GetGitHubConfig(context.Context, string) (GitHubConfig, error)
	GitHubConfigWorkers(context.Context, string) ([]string, error)
	UpdateGitHubAccount(context.Context, string, Account) error
	DeleteGitHubConfig(context.Context, string) error
}
type AccountChecker interface {
	CheckAccount(context.Context, string) (Account, error)
}
type Authorizer interface {
	Login(context.Context, func(DeviceCode)) (string, error)
}
type DeviceCode struct {
	UserCode        string `json:"user_code,omitempty"`
	VerificationURI string `json:"verification_uri,omitempty"`
}
type Account struct {
	ID     int64    `json:"id"`
	Login  string   `json:"login"`
	Scopes []string `json:"scopes"`
}
type View struct {
	GitHubConfig
	CredentialAvailable bool     `json:"credentialAvailable"`
	Workers             []string `json:"workers"`
}

// CredentialStatus describes stored authorization, not live GitHub validity or Pod adoption.
type CredentialStatus struct {
	GitHubConfig
	CredentialAvailable bool `json:"credentialAvailable"`
}

func (s *Service) credentialAvailable(ctx context.Context, c *GitHubConfig) (bool, error) {
	if s.secrets == nil {
		return false, nil
	}
	token, err := s.secrets.ReadGitHubToken(ctx, c.ID)
	if err != nil {
		return false, err
	}
	return c.SecretName == c.ID+"-oauth" && len(token) > 0 && c.AccountID > 0, nil
}

func (s *Service) Status(ctx context.Context, id string) (CredentialStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.store.GetGitHubConfig(ctx, id)
	if err != nil {
		return CredentialStatus{}, err
	}
	available, err := s.credentialAvailable(ctx, &c)
	if err != nil {
		return CredentialStatus{}, err
	}
	return CredentialStatus{GitHubConfig: c, CredentialAvailable: available}, nil
}

type Service struct {
	store    Store
	secrets  Secrets
	checker  AccountChecker
	mu       sync.Mutex
	root     context.Context
	login    Authorizer
	attempts map[string]*authorization
	wg       sync.WaitGroup
	closed   bool
}

func New(store Store, secrets Secrets, checker AccountChecker) *Service {
	return &Service{store: store, secrets: secrets, checker: checker, attempts: make(map[string]*authorization)}
}

// EnableAuthorization runs before serving requests or reconciling worker supply.
func (s *Service) EnableAuthorization(ctx context.Context, login Authorizer) error {
	if err := s.available(); err != nil {
		return err
	}
	cleanup, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := s.secrets.RetireGitHubPATs(cleanup); err != nil {
		return err
	}
	s.root, s.login = ctx, login
	return nil
}

func (s *Service) available() error {
	if s == nil || s.secrets == nil {
		return ErrUnavailable
	}
	return nil
}
func (s *Service) view(ctx context.Context, c GitHubConfig, available bool) (View, error) {
	workers, err := s.store.GitHubConfigWorkers(ctx, c.ID)
	if err != nil {
		return View{}, err
	}
	return View{GitHubConfig: c, CredentialAvailable: available, Workers: workers}, nil
}
func (s *Service) List(ctx context.Context) ([]View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	configs, err := s.store.ListGitHubConfigs(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]View, 0, len(configs))
	for _, c := range configs {
		available, err := s.credentialAvailable(ctx, &c)
		if err != nil {
			return nil, err
		}
		v, err := s.view(ctx, c, available)
		if err != nil {
			return nil, err
		}
		items = append(items, v)
	}
	return items, nil
}
func (s *Service) Check(ctx context.Context, id string) (View, error) {
	if err := s.available(); err != nil {
		return View{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.store.GetGitHubConfig(ctx, id)
	if err != nil {
		return View{}, err
	}
	token, err := s.secrets.ReadGitHubToken(ctx, id)
	if err != nil {
		return View{}, err
	}
	if c.SecretName != id+"-oauth" || c.AccountID <= 0 || len(token) == 0 {
		return View{}, fmt.Errorf("GitHub browser authorization required: %w", apperr.ErrConflict)
	}
	a, err := s.checker.CheckAccount(ctx, string(token))
	if err != nil {
		return View{}, err
	}
	if a.ID != c.AccountID {
		return View{}, fmt.Errorf("GitHub account differs; create another configuration: %w", apperr.ErrConflict)
	}
	if c.Login != a.Login {
		if err := s.store.UpdateGitHubAccount(ctx, id, a); err != nil {
			return View{}, err
		}
		c.Login = a.Login
	}
	return s.view(ctx, c, true)
}
func (s *Service) Resolve(ctx context.Context, id string) (GitHubConfig, error) {
	if err := s.available(); err != nil {
		return GitHubConfig{}, err
	}
	c, err := s.store.GetGitHubConfig(ctx, id)
	if err != nil {
		return c, err
	}
	token, err := s.secrets.ReadGitHubToken(ctx, id)
	if err != nil {
		return c, err
	}
	if c.SecretName != id+"-oauth" || c.AccountID <= 0 || len(token) == 0 {
		return c, fmt.Errorf("GitHub browser authorization required: %w", apperr.ErrConflict)
	}
	return c, nil
}

// Delete removes the guarded DB row first; retry by id cleans an orphan Secret.
func (s *Service) Delete(ctx context.Context, id string) error {
	if err := s.available(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy(id) {
		return fmt.Errorf("GitHub authorization not settled: %w", apperr.ErrConflict)
	}
	if err := s.store.DeleteGitHubConfig(ctx, id); err != nil {
		return err
	}
	return s.secrets.DeleteGitHubToken(ctx, id)
}

type SelectionReader interface {
	ContainerGitHubConfig(context.Context, string) (string, error)
	GetGitHubConfig(context.Context, string) (GitHubConfig, error)
}

// SelectedSecret supplies the shared OAuth Secret, never a worker-owned snapshot.
// A migrated, not-yet-authorized connection projects a missing OAuth Secret rather
// than the legacy credential. Worker startup/calls fail closed without new login.
func SelectedSecret(ctx context.Context, store SelectionReader, containerID string) (string, error) {
	id, err := store.ContainerGitHubConfig(ctx, containerID)
	if err != nil || id == "" {
		return "", err
	}
	config, err := store.GetGitHubConfig(ctx, id)
	if err != nil {
		return "", err
	}
	if config.SecretName != id+"-oauth" {
		return "", fmt.Errorf("GitHub connection migration required: %w", apperr.ErrConflict)
	}
	return config.SecretName, nil
}

func newConfigID() (string, error) {
	var raw [6]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate GitHub configuration id: %w", err)
	}
	return "github-" + hex.EncodeToString(raw[:]), nil
}

const authorizationTTL = 15 * time.Minute
