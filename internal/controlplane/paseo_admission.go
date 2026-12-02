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

type PaseoAdmissionError struct {
	Code   string
	Stage  string
	Reason string
}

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

func paseoRejection(code, stage, reason string) error {
	return &PaseoAdmissionError{Code: code, Stage: stage, Reason: reason}
}

func paseoCheckFailure(stage string, err error) error {
	code, reason := PaseoTargetUnavailable, "unclassified"
	var check *environment.WorkerCheckError
	switch {
	case errors.As(err, &check):
		stage, reason = check.Stage, check.Reason
		if check.Temporary {
			code = PaseoTemporary
		}
		if errors.Is(err, environment.ErrBridgeTargetChanged) {
			code = PaseoTargetChanged
		}
	case errors.Is(err, context.DeadlineExceeded):
		code, reason = PaseoTemporary, "timeout"
	case errors.Is(err, context.Canceled):
		reason = "canceled"
	case errors.Is(err, environment.ErrSpecDrift), errors.Is(err, environment.ErrConflict), errors.Is(err, environment.ErrInvalidSpec):
		reason = "invalid_state"
	}
	return paseoRejection(code, stage, reason)
}

type PaseoExecutionTarget struct {
	URL           string `json:"url"`
	PodUID        string `json:"podUid"`
	TLSServerName string `json:"tlsServerName"`
}

type PaseoLease struct {
	WorkerID        string               `json:"workerId"`
	ServerID        string               `json:"serverId"`
	Target          PaseoExecutionTarget `json:"target"`
	WorkerProviders []string             `json:"workerProviders"`
	Permissions     []string             `json:"permissions"`
	Grant           string               `json:"grant"`
	ExpiresAt       int64                `json:"expiresAt"`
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
	if errors.Is(err, apperr.ErrNotFound) || errors.Is(err, apperr.ErrConflict) || err == nil && owner == "" {
		return paseoPrincipal{}, "", paseoRejection(PaseoRevoked, "owner", "missing_or_invalid")
	}
	if err != nil {
		return paseoPrincipal{}, "", paseoCheckFailure("owner", err)
	}
	account, err := s.accounts.GetAccount(ctx, owner)
	if errors.Is(err, apperr.ErrNotFound) || err == nil && !account.Enabled {
		return paseoPrincipal{}, "", paseoRejection(PaseoRevoked, "account", "missing_or_disabled")
	}
	if err != nil {
		return paseoPrincipal{}, "", paseoCheckFailure("account", err)
	}
	password, uid, err := s.credentials.ReadPaseoPasswordGeneration(ctx, id)
	if errors.Is(err, environment.ErrObjectNotFound) || errors.Is(err, environment.ErrSpecDrift) || errors.Is(err, environment.ErrConflict) || err == nil && uid == "" {
		return paseoPrincipal{}, "", paseoRejection(PaseoRevoked, "password_secret", "missing_or_invalid")
	}
	if err != nil {
		return paseoPrincipal{}, "", paseoCheckFailure("password_secret", err)
	}
	return paseoPrincipal{Owner: owner, OwnerRevision: account.Revision, PasswordUID: uid}, password, nil
}

type paseoWorkerEvidence struct {
	serverID string
	target   PaseoExecutionTarget
}

func paseoWorkerRefs(before *environment.Container) (*environment.K8sRefs, []string, error) {
	if before.Status == environment.StatusReleased {
		return nil, nil, paseoRejection(PaseoReleased, "worker_state", "released")
	}
	var refs environment.K8sRefs
	if before.Status != environment.StatusRunning || json.Unmarshal([]byte(before.K8sRefsJSON), &refs) != nil || !refs.Complete || refs.Service == "" || refs.Combination == nil {
		return nil, nil, paseoRejection(PaseoTargetUnavailable, "worker_state", "invalid_running_refs")
	}
	providers := make([]string, 0, min(len(refs.Combination.Agents), 2))
	for _, provider := range [...]string{"codex", "omp"} {
		if _, installed := refs.Combination.Agents[provider]; installed {
			providers = append(providers, provider)
		}
	}
	if len(providers) == 0 {
		return nil, nil, paseoRejection(PaseoTargetUnavailable, "worker_state", "no_installed_provider")
	}
	return &refs, providers, nil
}

func (s *PaseoAdmission) current(ctx context.Context, before *environment.Container, refs *environment.K8sRefs, principal paseoPrincipal, grant *paseoGrant) (paseoWorkerEvidence, error) {
	var worker paseoWorkerEvidence
	serverID, err := s.credentials.ReadPaseoServerID(ctx, before.ID)
	if err != nil {
		return worker, paseoCheckFailure("server_identity", err)
	}
	if serverID == "" {
		return worker, paseoRejection(PaseoTargetUnavailable, "server_identity", "missing_or_invalid")
	}
	dns := refs.Service + "." + s.namespace + ".svc.cluster.local"
	target := PaseoExecutionTarget{URL: "wss://" + net.JoinHostPort(dns, "4601") + "/v1/process", TLSServerName: dns}
	if grant != nil {
		if grant.ServerID != serverID {
			return worker, paseoRejection(PaseoTargetChanged, "server_identity", "changed")
		}
		if grant.Purpose != "schedule" {
			target.PodUID = grant.Target.PodUID
			if target.PodUID == "" || grant.Target != target {
				return worker, paseoRejection(PaseoTargetChanged, "worker_state", "target_changed")
			}
		}
	}
	uid, err := s.environment.VerifiedBridgeWorker(ctx, before, refs, target.PodUID)
	if err != nil {
		return worker, paseoCheckFailure("worker_target", err)
	}
	if uid == "" {
		return worker, paseoRejection(PaseoTargetUnavailable, "worker_target", "missing_pod_uid")
	}
	// WorkerOps can call Central from inside a CP operation that holds the
	// lifecycle lock. Recheck the observations without taking that lock.
	after, err := s.environment.Get(ctx, before.ID)
	if errors.Is(err, apperr.ErrNotFound) {
		return worker, paseoRejection(PaseoTargetChanged, "worker_recheck", "not_found")
	}
	if err != nil {
		return worker, paseoCheckFailure("worker_recheck", err)
	}
	if after.Status != before.Status || after.DesiredRevision != before.DesiredRevision || after.K8sRefsJSON != before.K8sRefsJSON {
		return worker, paseoRejection(PaseoTargetChanged, "worker_recheck", "changed")
	}
	latest, _, err := s.principal(ctx, before.ID)
	if err != nil {
		return worker, err
	}
	if latest != principal {
		return worker, paseoRejection(PaseoRevoked, "principal_recheck", "changed")
	}
	target.PodUID = uid
	return paseoWorkerEvidence{serverID: serverID, target: target}, nil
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
		return PaseoLease{}, paseoCheckFailure("worker_lookup", err)
	}
	principal, current, err := s.principal(ctx, id)
	if err != nil {
		return PaseoLease{}, err
	}
	want, got := sha256.Sum256([]byte(current)), sha256.Sum256([]byte(password))
	if subtle.ConstantTimeCompare(want[:], got[:]) != 1 {
		return PaseoLease{}, paseoFailure(PaseoInvalidCredentials)
	}
	refs, providers, err := paseoWorkerRefs(&before)
	if err != nil {
		return PaseoLease{}, err
	}
	worker, err := s.current(ctx, &before, refs, principal, nil)
	if err != nil {
		return PaseoLease{}, err
	}
	return s.issue(paseoGrant{WorkerID: id, ServerID: worker.serverID, Principal: principal, Target: worker.target, Purpose: "session"}, providers), nil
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
		return PaseoLease{}, paseoCheckFailure("worker_lookup", err)
	}
	// Reject invalid state already observed for a signed grant before another
	// dependency can fail transiently.
	refs, providers, err := paseoWorkerRefs(&before)
	if err != nil {
		return PaseoLease{}, err
	}
	principal, _, err := s.principal(ctx, grant.WorkerID)
	if err != nil {
		return PaseoLease{}, err
	}
	if grant.Principal != principal {
		return PaseoLease{}, paseoRejection(PaseoRevoked, "principal", "changed")
	}
	worker, err := s.current(ctx, &before, refs, principal, &grant)
	if err != nil {
		return PaseoLease{}, err
	}
	if grant.Purpose == "schedule" {
		grant.Purpose, grant.Target = "schedule-run", worker.target
	}
	return s.issue(grant, providers), nil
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

func (s *PaseoAdmission) issue(grant paseoGrant, providers []string) PaseoLease {
	grant.ExpiresAt = time.Now().Add(paseoLeaseTTL).UnixMilli()
	permissions := []string{"automation.execute"}
	if grant.Purpose == "session" {
		permissions = []string{"daemon.read", "daemon.manage", "tunnel.manage", "access.manage", "workspace.read", "workspace.write", "workspace.manage", "automation.manage", "hub.execute"}
	}
	return PaseoLease{WorkerID: grant.WorkerID, ServerID: grant.ServerID, Target: grant.Target, WorkerProviders: providers, Grant: s.seal(grant), ExpiresAt: grant.ExpiresAt, Permissions: permissions}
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
