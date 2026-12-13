package connections

import (
	"context"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"regexp"
	"strings"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

// Authorization contains only browser-safe progress. No native output is retained.
type Authorization struct {
	ID       string `json:"id"`
	ConfigID string `json:"configId"`
	State    string `json:"state"`
	DeviceCode
	ExpiresAt     time.Time `json:"expiresAt"`
	Error         string    `json:"error,omitempty"`
	GrantedScopes []string  `json:"grantedScopes,omitempty"`
}
type authorization struct {
	Authorization
	name, requestedConfig string
	ownerID               string
	cancel                context.CancelFunc
	done                  chan struct{}
}

var attemptID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func active(state string) bool {
	return state == "starting" || state == "waiting" || state == "checking" || state == "saving"
}
func (s *Service) busy(configID string) bool {
	for _, a := range s.attempts {
		if a.ConfigID == configID && (active(a.State) || a.State == "unconfirmed") {
			return true
		}
	}
	return false
}

// StartAuthorization is idempotent by a caller-chosen attempt id. A lost HTTP
// response can only resume this attempt, never dispatch a second credential save.
func (s *Service) StartAuthorization(ctx context.Context, id, name, configID string) (Authorization, error) {
	if err := s.available(); err != nil {
		return Authorization{}, err
	}
	name = strings.TrimSpace(name)
	if !attemptID.MatchString(id) || (name == "") == (configID == "") || len(name) > 256 {
		return Authorization{}, fmt.Errorf("attempt id and exactly one of name/configId required: %w", apperr.ErrInvalid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.login == nil || s.root.Err() != nil {
		return Authorization{}, ErrUnavailable
	}
	if a := s.attempts[id]; a != nil {
		if a.ownerID != accounts.OwnerID(ctx) {
			return Authorization{}, apperr.ErrNotFound
		}
		if a.name != name || a.requestedConfig != configID {
			return Authorization{}, fmt.Errorf("authorization id already used: %w", apperr.ErrConflict)
		}
		return a.Authorization, nil
	}
	if configID != "" {
		if _, err := s.store.GetGitHubConfig(ctx, configID); err != nil {
			return Authorization{}, err
		}
		if s.busy(configID) {
			return Authorization{}, fmt.Errorf("GitHub authorization not settled: %w", apperr.ErrConflict)
		}
	} else {
		var err error
		configID, err = newConfigID()
		if err != nil {
			return Authorization{}, err
		}
		if err = s.store.CreateGitHubConfig(ctx, GitHubConfig{ID: configID, Name: name, SecretName: configID + "-oauth"}); err != nil {
			return Authorization{}, err
		}
	}
	expires := time.Now().Add(authorizationTTL)
	loginCtx, cancel := context.WithDeadline(s.root, expires)
	a := &authorization{Authorization: Authorization{ID: id, ConfigID: configID, State: "starting", ExpiresAt: expires}, name: name, ownerID: accounts.OwnerID(ctx), requestedConfig: "", cancel: cancel, done: make(chan struct{})}
	if name == "" {
		a.requestedConfig = configID
	}
	s.attempts[id] = a
	s.wg.Add(1)
	go s.authorize(loginCtx, a)
	return a.Authorization, nil
}

func (s *Service) authorize(ctx context.Context, a *authorization) {
	defer s.wg.Done()
	defer close(a.done)
	defer a.cancel()
	token, err := s.login.Login(ctx, func(code DeviceCode) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if active(a.State) && ctx.Err() == nil {
			a.DeviceCode, a.State = code, "waiting"
		}
	})
	s.mu.Lock()
	if errors.Is(err, ErrLoginCleanup) {
		a.State, a.Error, a.DeviceCode = "failed", ErrLoginCleanup.Error(), DeviceCode{}
		s.mu.Unlock()
		return
	}
	if !s.canContinue(ctx, a, err, "GitHub login failed") {
		s.mu.Unlock()
		return
	}
	a.State, a.DeviceCode = "checking", DeviceCode{}
	s.mu.Unlock()
	account, err := s.checker.CheckAccount(ctx, token)
	s.mu.Lock()
	if !s.canContinue(ctx, a, err, "GitHub account or granted scopes check failed") {
		s.mu.Unlock()
		return
	}
	c, err := s.store.GetGitHubConfig(ctx, a.ConfigID)
	if err == nil && c.AccountID != 0 && c.AccountID != account.ID {
		err = apperr.ErrConflict
	}
	if err != nil {
		a.State, a.Error = "failed", "GitHub account differs or configuration unavailable"
		s.mu.Unlock()
		return
	}
	if err = s.store.UpdateGitHubAccount(ctx, c.ID, account); err != nil {
		a.State, a.Error = "failed", "GitHub account metadata save failed"
		s.mu.Unlock()
		return
	}
	// Cancellation/deadline is checked immediately before crossing the write boundary.
	if !s.canContinue(ctx, a, nil, "") {
		s.mu.Unlock()
		return
	}
	a.State, a.GrantedScopes = "saving", account.Scopes
	s.mu.Unlock()
	// Once dispatched, cancellation cannot assert that the old credential survived.
	// No retry or cleanup write follows an unconfirmed Secret save.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	err = s.secrets.WriteGitHubToken(saveCtx, c.ID, []byte(token))
	cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case errors.Is(err, ErrSaveUnknown):
		a.State, a.Error = "unconfirmed", "GitHub credential save result unconfirmed"
	case err != nil:
		a.State, a.Error = "failed", "GitHub credential save failed"
	default:
		a.State = "succeeded"
	}
}

// Called under mu. Cancelled/expired attempts cannot reach the Secret adapter,
// including when a process or checker returns a successful late result.
func (s *Service) canContinue(ctx context.Context, a *authorization, err error, message string) bool {
	if !active(a.State) {
		return false
	}
	if ctx.Err() != nil {
		a.State = "cancelled"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			a.State = "expired"
		}
		a.DeviceCode = DeviceCode{}
		return false
	}
	if err != nil {
		a.State, a.Error, a.DeviceCode = "failed", message, DeviceCode{}
		return false
	}
	return true
}

func (s *Service) Authorization(id string) (Authorization, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a := s.attempts[id]; a != nil {
		return a.Authorization, nil
	}
	return Authorization{}, apperr.ErrNotFound
}
func (s *Service) CancelAuthorization(id string) (Authorization, error) {
	s.mu.Lock()
	a := s.attempts[id]
	if a == nil {
		s.mu.Unlock()
		return Authorization{}, apperr.ErrNotFound
	}
	if active(a.State) && a.State != "saving" {
		a.DeviceCode = DeviceCode{}
		a.cancel()
		s.mu.Unlock()
		<-a.done // Return cancelled only after gh has stopped and its directory is gone.
		return s.Authorization(id)
	}
	result := a.Authorization
	s.mu.Unlock()
	return result, nil
}
func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	for _, a := range s.attempts {
		if active(a.State) && a.State != "saving" {
			a.cancel()
		}
	}
	s.mu.Unlock()
	s.wg.Wait()
}
