package sandbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	ErrCallerConflict = errors.New("sandbox caller identity or revision conflict")
	callerIDPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

func ValidCallerID(id string) bool { return callerIDPattern.MatchString(id) }

func (p CallerPolicy) Validate() error {
	if !ValidCallerID(p.CallerID) || p.MaxActive < 0 || p.MaxQueued < 0 {
		return invalidArg("invalid caller ID or quota")
	}
	g := p.Gateway
	if g == nil {
		return nil
	}
	if len(g.Models) == 0 || g.MaxRequests < GatewayMaxRequestsMin || g.MaxRequests > GatewayMaxRequestsMax || g.MaxConcurrent < GatewayMaxConcurrentMin || g.MaxConcurrent > GatewayMaxConcurrentMax {
		return invalidArg("invalid gateway limits or missing models")
	}
	seen := make(map[string]bool, len(g.Models))
	for _, m := range g.Models {
		if m == "" || len(m) > 256 || !utf8.ValidString(m) || strings.ContainsAny(m, "*?") || strings.IndexFunc(m, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) >= 0 || seen[m] {
			return invalidArg("invalid or duplicate gateway model")
		}
		seen[m] = true
	}
	return nil
}

// CallerSeed is used only during the first enabled startup. The store never receives plaintext.
type CallerSeed struct {
	CallerPolicy
	Digests [][32]byte
}

type Caller struct {
	CallerPolicy
	Enabled  bool     `json:"enabled"`
	Revision int64    `json:"revision"`
	KeyIDs   []string `json:"keyIds"`
}

type IssuedKey struct {
	Caller Caller `json:"caller"`
	KeyID  string `json:"keyId"`
	Token  string `json:"token"`
}

// A zero expected revision means insert only. Every change advances the same revision.
type CallerChange struct {
	CallerID    string
	Revision    int64
	Policy      *CallerPolicy
	Enabled     bool
	AddDigest   *[32]byte
	RevokeKeyID string
}

func (s *Service) AuthenticateCaller(ctx context.Context, token string) (string, error) {
	return s.store.AuthenticateSandboxCaller(ctx, sha256.Sum256([]byte(token)))
}

func (s *Service) ListCallers(ctx context.Context) ([]Caller, error) {
	return s.store.ListSandboxCallers(ctx)
}

func (s *Service) GetCaller(ctx context.Context, id string) (Caller, error) {
	return s.store.GetSandboxCaller(ctx, id)
}

func (s *Service) CreateCaller(ctx context.Context, policy CallerPolicy) (IssuedKey, error) {
	if err := policy.Validate(); err != nil {
		return IssuedKey{}, err
	}
	return s.issueKey(ctx, CallerChange{CallerID: policy.CallerID, Policy: &policy, Enabled: true})
}

func (s *Service) IssueCallerKey(ctx context.Context, id string, revision int64) (IssuedKey, error) {
	if revision < 1 {
		return IssuedKey{}, invalidArg("positive revision required")
	}
	return s.issueKey(ctx, CallerChange{CallerID: id, Revision: revision})
}

func (s *Service) issueKey(ctx context.Context, change CallerChange) (IssuedKey, error) {
	var raw [32]byte
	rand.Read(raw[:])
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	digest := sha256.Sum256([]byte(token))
	change.AddDigest = &digest
	caller, keyID, err := s.store.ChangeSandboxCaller(ctx, change)
	if err != nil {
		return IssuedKey{}, err
	}
	return IssuedKey{Caller: caller, KeyID: keyID, Token: token}, nil
}

func (s *Service) RevokeCallerKey(ctx context.Context, id string, revision int64, keyID string) (Caller, error) {
	if revision < 1 || keyID == "" {
		return Caller{}, invalidArg("positive revision and key ID required")
	}
	caller, _, err := s.store.ChangeSandboxCaller(ctx, CallerChange{CallerID: id, Revision: revision, RevokeKeyID: keyID})
	return caller, err
}

func (s *Service) UpdateCaller(ctx context.Context, policy CallerPolicy, enabled bool, revision int64) (Caller, error) {
	if revision < 1 {
		return Caller{}, invalidArg("positive revision required")
	}
	if err := policy.Validate(); err != nil {
		return Caller{}, err
	}
	caller, _, err := s.store.ChangeSandboxCaller(ctx, CallerChange{CallerID: policy.CallerID, Revision: revision, Policy: &policy, Enabled: enabled})
	return caller, err
}
