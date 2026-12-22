package accounts

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/support/audit"
	"golang.org/x/crypto/bcrypt"
	"sync"
)

var ErrUnauthorized = errors.New("unauthorized")
var ErrForbidden = errors.New("account operation forbidden")

type Store interface {
	GetAccount(context.Context, string) (User, error)
	FindAccount(context.Context, string) (User, error)
	Administrator(context.Context) (User, error)
	ListAccounts(context.Context) ([]User, error)
	CreateAccount(context.Context, User) error
	RenameAccount(context.Context, string, string) error
	UpdateAccount(context.Context, User, int64) error
	AppendAuditLog(context.Context, *audit.AuditLog) error
}
type Service struct {
	store        Store
	dummyHash    string
	passwordCost int
}

// The unknown-account verifier is immutable and independent of any store.
var dummyPasswordHash = sync.OnceValues(func() (string, error) {
	return makeDummyPasswordHash(bcrypt.DefaultCost)
})

var testDummyPasswordHash = sync.OnceValues(func() (string, error) {
	return makeDummyPasswordHash(bcrypt.MinCost)
})

func makeDummyPasswordHash(cost int) (string, error) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", fmt.Errorf("prepare password verifier: %w", err)
	}
	return hashPassword(hex.EncodeToString(secret[:]), cost)
}

func New(store Store) (*Service, error) {
	hash, err := dummyPasswordHash()
	if err != nil {
		return nil, err
	}
	return &Service{store: store, dummyHash: hash, passwordCost: bcrypt.DefaultCost}, nil
}

// NewWithMinCostForTest uses real bcrypt at bcrypt.MinCost for test fixtures.
// Production code must use New; TestNewWithMinCostForTestNotUsedInProduction
// enforces that no non-test file references this constructor.
func NewWithMinCostForTest(store Store) (*Service, error) {
	hash, err := testDummyPasswordHash()
	if err != nil {
		return nil, err
	}
	return &Service{store: store, dummyHash: hash, passwordCost: bcrypt.MinCost}, nil
}
func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate account identifier: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}
func (s *Service) Authenticate(ctx context.Context, name, password string) (User, Credential, error) {
	u, err := s.store.FindAccount(ctx, name)
	if err != nil && !errors.Is(err, apperr.ErrNotFound) {
		return User{}, Credential{}, err
	}
	hash := s.dummyHash
	if err == nil && u.Enabled {
		hash = u.PasswordHash
	}
	valid := len(password) <= 72 && bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
	if err != nil || !u.Enabled || !valid {
		return User{}, Credential{}, ErrUnauthorized
	}
	return u, Credential{u.ID, u.Revision}, nil
}

// Session reads current state, so late login results and re-enabled accounts
// cannot revive a credential revoked by a completed account change.
func (s *Service) Session(ctx context.Context, c Credential) (User, error) {
	u, err := s.store.GetAccount(ctx, c.UserID)
	if errors.Is(err, apperr.ErrNotFound) {
		return User{}, ErrUnauthorized
	}
	if err != nil {
		return User{}, err
	}
	if !u.Enabled || u.Revision != c.Revision {
		return User{}, ErrUnauthorized
	}
	return u, nil
}
func (s *Service) Administrator(ctx context.Context) (User, error) {
	u, err := s.store.Administrator(ctx)
	if errors.Is(err, apperr.ErrNotFound) {
		return User{}, ErrUnauthorized
	}
	if err != nil {
		return User{}, err
	}
	if !u.Enabled || !u.Admin {
		return User{}, ErrUnauthorized
	}
	return u, nil
}
func (s *Service) actor(ctx context.Context, id string, admin bool) (User, error) {
	u, err := s.store.GetAccount(ctx, id)
	if err != nil {
		return User{}, err
	}
	if !u.Enabled {
		return User{}, ErrUnauthorized
	}
	if admin && (!u.Admin || u.MustChangePassword) {
		return User{}, ErrForbidden
	}
	return u, nil
}
func (s *Service) record(ctx context.Context, who, action, target string) error {
	id, err := newID()
	if err != nil {
		return err
	}
	if err = s.store.AppendAuditLog(ctx, &audit.AuditLog{ID: id, Who: who, Action: action, Target: "account:" + target}); err != nil {
		return fmt.Errorf("account changed but audit append failed: %w", err)
	}
	return nil
}
func (s *Service) create(ctx context.Context, name, password string, admin bool, who string) (User, error) {
	if err := ValidateUsername(name); err != nil {
		return User{}, err
	}
	hash, err := hashPassword(password, s.passwordCost)
	if err != nil {
		return User{}, err
	}
	id, err := newID()
	if err != nil {
		return User{}, err
	}
	u := User{ID: id, Username: name, Admin: admin, Enabled: true, MustChangePassword: !admin, PasswordHash: hash, Revision: 1}
	if err = s.store.CreateAccount(ctx, u); err != nil {
		return User{}, err
	}
	return u, s.record(ctx, who, "account.created", u.ID)
}
func (s *Service) Initialize(ctx context.Context, name, password string) (User, error) {
	return s.create(ctx, name, password, true, "deployment")
}
func (s *Service) Create(ctx context.Context, actor, name string) (PasswordIssue, error) {
	if _, err := s.actor(ctx, actor, true); err != nil {
		return PasswordIssue{}, err
	}
	password := rand.Text()
	u, err := s.create(ctx, name, password, false, actor)
	if err != nil {
		return PasswordIssue{}, err
	}
	return PasswordIssue{User: u, TemporaryPassword: password}, nil
}
func (s *Service) List(ctx context.Context, actor string) ([]User, error) {
	if _, err := s.actor(ctx, actor, true); err != nil {
		return nil, err
	}
	return s.store.ListAccounts(ctx)
}
func (s *Service) Rename(ctx context.Context, actor, name string) (User, error) {
	if err := ValidateUsername(name); err != nil {
		return User{}, err
	}
	u, err := s.actor(ctx, actor, false)
	if err != nil {
		return User{}, err
	}
	if u.MustChangePassword {
		return User{}, ErrForbidden
	}
	u.Username = name
	if err = s.store.RenameAccount(ctx, u.ID, name); err != nil {
		return User{}, err
	}
	return u, s.record(ctx, actor, "account.renamed", u.ID)
}
func (s *Service) ChangePassword(ctx context.Context, actor, current, password string) (User, Credential, error) {
	u, err := s.actor(ctx, actor, false)
	if err != nil {
		return User{}, Credential{}, err
	}
	if len(current) > 72 || bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(current)) != nil {
		return User{}, Credential{}, ErrForbidden
	}
	if u.MustChangePassword && current == password {
		return User{}, Credential{}, fmt.Errorf("new password must differ from temporary password: %w", apperr.ErrInvalid)
	}
	u.MustChangePassword = false
	updated, err := s.password(ctx, u, actor, password, "account.password_changed")
	if err != nil {
		return User{}, Credential{}, err
	}
	return updated, Credential{UserID: updated.ID, Revision: updated.Revision}, nil
}
func (s *Service) password(ctx context.Context, u User, actor, password, action string) (User, error) {
	hash, err := hashPassword(password, s.passwordCost)
	if err != nil {
		return User{}, err
	}
	expected := u.Revision
	u.PasswordHash = hash
	u.Revision++
	if err = s.store.UpdateAccount(ctx, u, expected); err != nil {
		return User{}, err
	}
	if err = s.record(ctx, actor, action, u.ID); err != nil {
		return User{}, err
	}
	return u, nil
}
func (s *Service) ordinary(ctx context.Context, actor, id string) (User, error) {
	if _, err := s.actor(ctx, actor, true); err != nil {
		return User{}, err
	}
	u, err := s.store.GetAccount(ctx, id)
	if err != nil {
		return User{}, err
	}
	if u.Admin {
		return User{}, ErrForbidden
	}
	return u, nil
}
func (s *Service) ResetPassword(ctx context.Context, actor, id string) (PasswordIssue, error) {
	u, err := s.ordinary(ctx, actor, id)
	if err != nil {
		return PasswordIssue{}, err
	}
	password := rand.Text()
	u.MustChangePassword = true
	updated, err := s.password(ctx, u, actor, password, "account.password_reset")
	if err != nil {
		return PasswordIssue{}, err
	}
	return PasswordIssue{User: updated, TemporaryPassword: password}, nil
}
func (s *Service) SetEnabled(ctx context.Context, actor, id string, enabled bool) (User, error) {
	u, err := s.ordinary(ctx, actor, id)
	if err != nil {
		return User{}, err
	}
	expected := u.Revision
	u.Enabled = enabled
	u.Revision++
	if err = s.store.UpdateAccount(ctx, u, expected); err != nil {
		return User{}, err
	}
	action := "account.disabled"
	if enabled {
		action = "account.enabled"
	}
	return u, s.record(ctx, actor, action, u.ID)
}

// Recover is an offline deployment operation, never a Bearer bypass.
func (s *Service) Recover(ctx context.Context, password string) error {
	u, err := s.store.Administrator(ctx)
	if err != nil {
		return err
	}
	_, err = s.password(ctx, u, "deployment", password, "account.password_recovered")
	return err
}
