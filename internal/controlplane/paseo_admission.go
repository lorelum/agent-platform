package controlplane

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"

	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/environment"
)

const paseoLeaseTTL = time.Minute

var paseoWorkerID = regexp.MustCompile(`^` + environment.PaseoHostnamePrefix + `[a-f0-9]{12}$`)

type paseoAuthority interface {
	ResourceOwner(context.Context, string, string) (string, error)
	GetAccount(context.Context, string) (accounts.User, error)
}

type paseoCredentials interface {
	ReadPaseoPasswordGeneration(context.Context, string) (password, uid string, err error)
	ReadPaseoServerID(context.Context, string) (string, error)
}

type PaseoAdmission struct {
	environment       *environment.Service
	accounts          paseoAuthority
	credentials       paseoCredentials
	suffix, namespace string
	key               [32]byte
}

func NewPaseoAdmission(env *environment.Service, accounts paseoAuthority, credentials paseoCredentials, suffix, namespace string, key []byte) (*PaseoAdmission, error) {
	if env == nil || accounts == nil || credentials == nil || suffix == "" || namespace == "" || len(key) != 32 {
		return nil, fmt.Errorf("invalid Paseo admission dependencies: %w", apperr.ErrInvalid)
	}
	return &PaseoAdmission{environment: env, accounts: accounts, credentials: credentials, suffix: suffix, namespace: namespace, key: [32]byte(key)}, nil
}

type PaseoAdmissionError struct{ Code string }

func (e *PaseoAdmissionError) Error() string { return e.Code }

const (
	PaseoInvalidCredentials = "invalid_credentials"
	PaseoRevoked            = "authorization_revoked"
	PaseoUnknownWorker      = "unknown_worker"
	PaseoReleased           = "worker_released"
	PaseoTargetChanged      = "target_changed"
	PaseoTargetUnavailable  = "target_unavailable"
	PaseoTemporary          = "temporarily_unavailable"
)

func paseoFailure(code string) error { return &PaseoAdmissionError{Code: code} }

type PaseoExecutionTarget struct {
	URL           string `json:"url"`
	PodUID        string `json:"podUid"`
	TLSServerName string `json:"tlsServerName"`
}

type PaseoLease struct {
	WorkerID    string               `json:"workerId"`
	ServerID    string               `json:"serverId"`
	Target      PaseoExecutionTarget `json:"target"`
	Permissions []string             `json:"permissions"`
	Grant       string               `json:"grant"`
	ExpiresAt   int64                `json:"expiresAt"`
}

type paseoPrincipal struct {
	Owner         string `json:"owner"`
	OwnerRevision int64  `json:"ownerRevision"`
	PasswordUID   string `json:"passwordUid"`
}

type paseoGrant struct {
	WorkerID   string               `json:"workerId"`
	ServerID   string               `json:"serverId"`
	Principal  paseoPrincipal       `json:"principal"`
	Target     PaseoExecutionTarget `json:"target"`
	Purpose    string               `json:"purpose"`
	ScheduleID string               `json:"scheduleId,omitempty"`
	ExpiresAt  int64                `json:"expiresAt,omitempty"`
}

func (s *PaseoAdmission) principal(ctx context.Context, id string) (paseoPrincipal, string, error) {
	owner, err := s.accounts.ResourceOwner(ctx, "containers", id)
	if errors.Is(err, apperr.ErrNotFound) || err == nil && owner == "" {
		return paseoPrincipal{}, "", paseoFailure(PaseoRevoked)
	}
	if err != nil {
		return paseoPrincipal{}, "", paseoFailure(PaseoTemporary)
	}
	account, err := s.accounts.GetAccount(ctx, owner)
	if errors.Is(err, apperr.ErrNotFound) || err == nil && !account.Enabled {
		return paseoPrincipal{}, "", paseoFailure(PaseoRevoked)
	}
	if err != nil {
		return paseoPrincipal{}, "", paseoFailure(PaseoTemporary)
	}
	password, uid, err := s.credentials.ReadPaseoPasswordGeneration(ctx, id)
	if errors.Is(err, environment.ErrObjectNotFound) || errors.Is(err, environment.ErrSpecDrift) || err == nil && uid == "" {
		return paseoPrincipal{}, "", paseoFailure(PaseoRevoked)
	}
	if err != nil {
		return paseoPrincipal{}, "", paseoFailure(PaseoTemporary)
	}
	return paseoPrincipal{Owner: owner, OwnerRevision: account.Revision, PasswordUID: uid}, password, nil
}

func (s *PaseoAdmission) current(ctx context.Context, before environment.Container, principal paseoPrincipal) (string, PaseoExecutionTarget, error) {
	var target PaseoExecutionTarget
	if before.Status == environment.StatusReleased {
		return "", target, paseoFailure(PaseoReleased)
	}
	var refs environment.K8sRefs
	if before.Status != environment.StatusRunning || json.Unmarshal([]byte(before.K8sRefsJSON), &refs) != nil || !refs.Complete || refs.Service == "" {
		return "", target, paseoFailure(PaseoTargetUnavailable)
	}
	serverID, err := s.credentials.ReadPaseoServerID(ctx, before.ID)
	if err != nil {
		return "", target, paseoFailure(PaseoTargetUnavailable)
	}
	uid, revision, err := s.environment.VerifiedBridgeWorker(ctx, before.ID)
	if err != nil || uid == "" {
		return "", target, paseoFailure(PaseoTargetUnavailable)
	}
	// WorkerOps can call Central from inside a CP operation that holds the
	// lifecycle lock. Recheck the observations without taking that lock.
	after, err := s.environment.Get(ctx, before.ID)
	if err != nil || after.Status != before.Status || revision != before.DesiredRevision || after.DesiredRevision != revision || after.K8sRefsJSON != before.K8sRefsJSON {
		return "", target, paseoFailure(PaseoTargetChanged)
	}
	latest, _, err := s.principal(ctx, before.ID)
	if err != nil {
		return "", target, err
	}
	if latest != principal {
		return "", target, paseoFailure(PaseoRevoked)
	}
	dns := refs.Service + "." + s.namespace + ".svc.cluster.local"
	return serverID, PaseoExecutionTarget{URL: "wss://" + net.JoinHostPort(dns, "4601") + "/v1/process", PodUID: uid, TLSServerName: dns}, nil
}

func (s *PaseoAdmission) Admit(ctx context.Context, host, password string) (PaseoLease, error) {
	id, ok := strings.CutSuffix(strings.ToLower(host), "."+s.suffix)
	if !ok || !paseoWorkerID.MatchString(id) {
		return PaseoLease{}, paseoFailure(PaseoUnknownWorker)
	}
	before, err := s.environment.Get(ctx, id)
	if errors.Is(err, apperr.ErrNotFound) {
		return PaseoLease{}, paseoFailure(PaseoUnknownWorker)
	}
	if err != nil {
		return PaseoLease{}, paseoFailure(PaseoTemporary)
	}
	principal, current, err := s.principal(ctx, id)
	if err != nil {
		return PaseoLease{}, err
	}
	want, got := sha256.Sum256([]byte(current)), sha256.Sum256([]byte(password))
	if subtle.ConstantTimeCompare(want[:], got[:]) != 1 {
		return PaseoLease{}, paseoFailure(PaseoInvalidCredentials)
	}
	serverID, target, err := s.current(ctx, before, principal)
	if err != nil {
		return PaseoLease{}, err
	}
	return s.issue(paseoGrant{WorkerID: id, ServerID: serverID, Principal: principal, Target: target, Purpose: "session"}), nil
}

func (s *PaseoAdmission) Renew(ctx context.Context, token string) (PaseoLease, error) {
	grant, err := s.open(token)
	if err != nil {
		return PaseoLease{}, err
	}
	if grant.Purpose != "session" && grant.Purpose != "schedule-run" || grant.ExpiresAt <= time.Now().UnixMilli() {
		return PaseoLease{}, paseoFailure(PaseoRevoked)
	}
	return s.revalidate(ctx, grant)
}

func (s *PaseoAdmission) revalidate(ctx context.Context, grant paseoGrant) (PaseoLease, error) {
	before, err := s.environment.Get(ctx, grant.WorkerID)
	if errors.Is(err, apperr.ErrNotFound) {
		return PaseoLease{}, paseoFailure(PaseoRevoked)
	}
	if err != nil {
		return PaseoLease{}, paseoFailure(PaseoTemporary)
	}
	principal, _, err := s.principal(ctx, grant.WorkerID)
	if err != nil {
		return PaseoLease{}, err
	}
	if grant.Principal != principal {
		return PaseoLease{}, paseoFailure(PaseoRevoked)
	}
	serverID, target, err := s.current(ctx, before, principal)
	if err != nil {
		return PaseoLease{}, err
	}
	if grant.ServerID != serverID || grant.Purpose != "schedule" && grant.Target != target {
		return PaseoLease{}, paseoFailure(PaseoTargetChanged)
	}
	if grant.Purpose == "schedule" {
		grant.Purpose, grant.Target = "schedule-run", target
	}
	return s.issue(grant), nil
}

func (s *PaseoAdmission) AuthorizeSchedule(ctx context.Context, token, scheduleID string) (string, error) {
	grant, err := s.open(token)
	if err != nil {
		return "", err
	}
	if grant.Purpose != "session" || grant.ExpiresAt <= time.Now().UnixMilli() {
		return "", paseoFailure(PaseoRevoked)
	}
	if _, err := s.revalidate(ctx, grant); err != nil {
		return "", err
	}
	// The schedule proof only identifies an authorization. Every occurrence
	// must request a short lease for the current verified execution target.
	grant.Purpose, grant.ScheduleID, grant.ExpiresAt = "schedule", scheduleID, 0
	grant.Target = PaseoExecutionTarget{}
	return s.seal(grant), nil
}

func (s *PaseoAdmission) AdmitSchedule(ctx context.Context, token, scheduleID string) (PaseoLease, error) {
	grant, err := s.open(token)
	if err != nil {
		return PaseoLease{}, err
	}
	if grant.Purpose != "schedule" || grant.ScheduleID != scheduleID {
		return PaseoLease{}, paseoFailure(PaseoRevoked)
	}
	return s.revalidate(ctx, grant)
}

func (s *PaseoAdmission) issue(grant paseoGrant) PaseoLease {
	grant.ExpiresAt = time.Now().Add(paseoLeaseTTL).UnixMilli()
	permissions := []string{"automation.execute"}
	if grant.Purpose == "session" {
		permissions = []string{"daemon.read", "daemon.manage", "tunnel.manage", "access.manage", "workspace.read", "workspace.write", "workspace.manage", "automation.manage", "hub.execute"}
	}
	return PaseoLease{WorkerID: grant.WorkerID, ServerID: grant.ServerID, Target: grant.Target, Grant: s.seal(grant), ExpiresAt: grant.ExpiresAt, Permissions: permissions}
}

func (s *PaseoAdmission) seal(grant paseoGrant) string {
	data, _ := json.Marshal(grant)
	mac := hmac.New(sha256.New, s.key[:])
	_, _ = mac.Write(data)
	return base64.RawURLEncoding.EncodeToString(data) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *PaseoAdmission) open(token string) (paseoGrant, error) {
	var grant paseoGrant
	payload, signature, ok := strings.Cut(token, ".")
	if !ok {
		return grant, paseoFailure(PaseoRevoked)
	}
	data, dataErr := base64.RawURLEncoding.DecodeString(payload)
	sig, sigErr := base64.RawURLEncoding.DecodeString(signature)
	if dataErr != nil || sigErr != nil {
		return grant, paseoFailure(PaseoRevoked)
	}
	mac := hmac.New(sha256.New, s.key[:])
	_, _ = mac.Write(data)
	if !hmac.Equal(mac.Sum(nil), sig) || json.Unmarshal(data, &grant) != nil {
		return grant, paseoFailure(PaseoRevoked)
	}
	return grant, nil
}
