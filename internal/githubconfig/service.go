// Package githubconfig owns named github.com PAT configurations. It has no
// worker controller: resident selects references, Kubernetes projects Secrets.
package githubconfig

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lorelum/agent-platform/internal/storage"
)

const Version = "2.97.0"

var ErrUnavailable = errors.New("GitHub credential storage unavailable")

type Secrets interface {
	ReadGitHubPAT(context.Context, string) ([]byte, error)
	WriteGitHubPAT(context.Context, string, []byte) error
	DeleteGitHubPAT(context.Context, string) error
}
type Service struct {
	store   *storage.Store
	secrets Secrets
	client  *http.Client
	mu      sync.Mutex
}

func New(store *storage.Store, secrets Secrets) *Service {
	return &Service{store: store, secrets: secrets, client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

type Account struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}
type View struct {
	storage.GitHubConfig
	CredentialAvailable bool     `json:"credentialAvailable"`
	Workers             []string `json:"workers"`
}

func (s *Service) account(ctx context.Context, pat string) (Account, error) {
	if pat == "" || strings.ContainsAny(pat, "\r\n\x00") {
		return Account{}, fmt.Errorf("PAT is required and must be a single line: %w", storage.ErrInvalid)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/user", nil)
	if err != nil {
		return Account{}, fmt.Errorf("build GitHub account check: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+pat)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "agent-platform")
	resp, err := s.client.Do(req)
	if err != nil {
		return Account{}, fmt.Errorf("GitHub account check unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Account{}, fmt.Errorf("GitHub account check returned HTTP %d: %w", resp.StatusCode, storage.ErrInvalid)
	}
	var a Account
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&a) != nil || a.ID <= 0 || a.Login == "" {
		return Account{}, fmt.Errorf("invalid GitHub account response: %w", storage.ErrInvalid)
	}
	return a, nil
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
		return View{}, fmt.Errorf("name required (maximum 256 bytes): %w", storage.ErrInvalid)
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
	c := storage.GitHubConfig{ID: id, Name: name, AccountID: a.ID, Login: a.Login, SecretName: id + "-pat"}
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
func (s *Service) view(ctx context.Context, c storage.GitHubConfig, available bool) (View, error) {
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
		return View{}, fmt.Errorf("GitHub account differs; create another configuration: %w", storage.ErrConflict)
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
		return View{}, fmt.Errorf("PAT belongs to another GitHub account; create another configuration: %w", storage.ErrConflict)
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
func (s *Service) Resolve(ctx context.Context, id string) (storage.GitHubConfig, error) {
	if err := s.available(); err != nil {
		return storage.GitHubConfig{}, err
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
		return c, fmt.Errorf("GitHub PAT missing; replace PAT before selecting: %w", storage.ErrConflict)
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
