// Package connections owns named github.com PAT configurations. It has no
// worker controller: controlplane coordinates selection; adapters project Secrets.
package connections

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lorelum/agent-platform/internal/apperr"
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

type Secrets interface {
	ReadGitHubPAT(context.Context, string) ([]byte, error)
	WriteGitHubPAT(context.Context, string, []byte) error
	DeleteGitHubPAT(context.Context, string) error
}
type Service struct {
	store   Store
	secrets Secrets
	checker AccountChecker
	mu      sync.Mutex
}

type Store interface {
	CreateGitHubConfig(context.Context, GitHubConfig) error
	ListGitHubConfigs(context.Context) ([]GitHubConfig, error)
	GetGitHubConfig(context.Context, string) (GitHubConfig, error)
	GitHubConfigWorkers(context.Context, string) ([]string, error)
	UpdateGitHubLogin(context.Context, string, string) error
	DeleteGitHubConfig(context.Context, string) error
}
type AccountChecker interface {
	CheckAccount(context.Context, string) (Account, error)
}

func New(store Store, secrets Secrets, checker AccountChecker) *Service {
	return &Service{store: store, secrets: secrets, checker: checker}
}

type Account struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}
type View struct {
	GitHubConfig
	CredentialAvailable bool     `json:"credentialAvailable"`
	Workers             []string `json:"workers"`
}

func (s *Service) account(ctx context.Context, pat string) (Account, error) {
	if pat == "" || strings.ContainsAny(pat, "\r\n\x00") {
		return Account{}, fmt.Errorf("PAT is required and must be a single line: %w", apperr.ErrInvalid)
	}
	return s.checker.CheckAccount(ctx, pat)
}
func (s *Service) available() error {
	if s == nil || s.secrets == nil {
		return ErrUnavailable
	}
	return nil
}
func (s *Service) Create(ctx context.Context, name, pat string) (View, error) {
	if err := s.available(); err != nil {
		return View{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 256 {
		return View{}, fmt.Errorf("name required (maximum 256 bytes): %w", apperr.ErrInvalid)
	}
	a, err := s.account(ctx, pat)
	if err != nil {
		return View{}, err
	}
	var raw [6]byte
	if _, err = rand.Read(raw[:]); err != nil {
		return View{}, fmt.Errorf("generate GitHub configuration id: %w", err)
	}
	id := "github-" + hex.EncodeToString(raw[:])
	c := GitHubConfig{ID: id, Name: name, AccountID: a.ID, Login: a.Login, SecretName: id + "-pat"}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err = s.secrets.WriteGitHubPAT(ctx, id, []byte(pat)); err != nil {
		return View{}, err
	}
	if err = s.store.CreateGitHubConfig(ctx, c); err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		return View{}, errors.Join(err, s.secrets.DeleteGitHubPAT(cleanup, id))
	}
	return View{GitHubConfig: c, CredentialAvailable: true, Workers: []string{}}, nil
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
		available := false
		if s.secrets != nil {
			pat, err := s.secrets.ReadGitHubPAT(ctx, c.ID)
			if err != nil {
				return nil, err
			}
			available = len(pat) > 0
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
	pat, err := s.secrets.ReadGitHubPAT(ctx, id)
	if err != nil {
		return View{}, err
	}
	a, err := s.account(ctx, string(pat))
	if err != nil {
		return View{}, err
	}
	if a.ID != c.AccountID {
		return View{}, fmt.Errorf("GitHub account differs; create another configuration: %w", apperr.ErrConflict)
	}
	if c.Login != a.Login {
		if err := s.store.UpdateGitHubLogin(ctx, id, a.Login); err != nil {
			return View{}, err
		}
		c.Login = a.Login
	}
	return s.view(ctx, c, true)
}

// Rotate changes the same Secret without restarting workers.
func (s *Service) Rotate(ctx context.Context, id, pat string) (View, error) {
	if err := s.available(); err != nil {
		return View{}, err
	}
	a, err := s.account(ctx, pat)
	if err != nil {
		return View{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.store.GetGitHubConfig(ctx, id)
	if err != nil {
		return View{}, err
	}
	if a.ID != c.AccountID {
		return View{}, fmt.Errorf("PAT belongs to another GitHub account; create another configuration: %w", apperr.ErrConflict)
	}
	// Finish response reads and public metadata updates before changing the PAT.
	v, err := s.view(ctx, c, true)
	if err != nil {
		return View{}, err
	}
	if c.Login != a.Login {
		if err = s.store.UpdateGitHubLogin(ctx, id, a.Login); err != nil {
			return View{}, err
		}
		v.Login = a.Login
	}
	if err = s.secrets.WriteGitHubPAT(ctx, id, []byte(pat)); err != nil {
		return View{}, err
	}
	return v, nil
}
func (s *Service) Resolve(ctx context.Context, id string) (GitHubConfig, error) {
	if err := s.available(); err != nil {
		return GitHubConfig{}, err
	}
	c, err := s.store.GetGitHubConfig(ctx, id)
	if err != nil {
		return c, err
	}
	pat, err := s.secrets.ReadGitHubPAT(ctx, id)
	if err != nil {
		return c, err
	}
	if len(pat) == 0 {
		return c, fmt.Errorf("GitHub PAT missing; replace PAT before selecting: %w", apperr.ErrConflict)
	}
	return c, nil
}

// Delete removes the guarded DB row first. Secret failure is returned; retry by
// the same id cleans the orphan. The Secret never receives worker ownership.
func (s *Service) Delete(ctx context.Context, id string) error {
	if err := s.available(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.store.DeleteGitHubConfig(ctx, id); err != nil {
		return err
	}
	return s.secrets.DeleteGitHubPAT(ctx, id)
}

type SelectionReader interface {
	ContainerGitHubConfig(context.Context, string) (string, error)
	GetGitHubConfig(context.Context, string) (GitHubConfig, error)
}

// SelectedSecret preserves shared-current-PAT supply: it returns the named
// connection Secret, not a credential snapshot owned by the instance.
func SelectedSecret(ctx context.Context, store SelectionReader, containerID string) (string, error) {
	id, err := store.ContainerGitHubConfig(ctx, containerID)
	if err != nil || id == "" {
		return "", err
	}
	config, err := store.GetGitHubConfig(ctx, id)
	if err != nil {
		return "", err
	}
	return config.SecretName, nil
}
