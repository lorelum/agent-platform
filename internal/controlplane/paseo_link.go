package controlplane

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"time"

	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/paseo"
)

const (
	PaseoInvalidRequest     = "invalid_request"
	PaseoInvalidCredentials = "invalid_credentials"
	PaseoRevoked            = "authorization_revoked"
	PaseoUnknownWorker      = "unknown_worker"
	PaseoTargetChanged      = "target_changed"
	PaseoTargetUnavailable  = "target_unavailable"
	PaseoMaintenance        = "maintenance_required"
	PaseoTemporary          = "temporarily_unavailable"
)

// PaseoError has a stable code for the central process. Causes stay internal.
type PaseoError struct {
	Code  string
	cause error
}

func (e *PaseoError) Error() string             { return e.Code }
func (e *PaseoError) Unwrap() error             { return e.cause }
func paseoError(code string, cause error) error { return &PaseoError{Code: code, cause: cause} }

type PaseoAccountStore interface {
	ResourceOwner(context.Context, string, string) (string, error)
	GetAccount(context.Context, string) (accounts.User, error)
}

type PaseoLink struct {
	env               *environment.Service
	accounts          PaseoAccountStore
	suffix, namespace string
	private           ed25519.PrivateKey
	public            ed25519.PublicKey
	sessionTTL        time.Duration
}

func NewPaseoLink(env *environment.Service, accounts PaseoAccountStore, namespace, suffix string, private ed25519.PrivateKey, sessionTTL time.Duration) (*PaseoLink, error) {
	if env == nil || accounts == nil || namespace == "" || suffix == "" || len(private) != ed25519.PrivateKeySize ||
		sessionTTL <= 0 || sessionTTL > paseo.SessionTTL {
		return nil, fmt.Errorf("invalid central Paseo configuration: %w", apperr.ErrInvalid)
	}
	// The central and worker verifiers measure remaining time on their own clocks.
	const clockSkewBudget = time.Second
	return &PaseoLink{env: env, accounts: accounts, namespace: namespace, suffix: suffix,
		private: private, public: private.Public().(ed25519.PublicKey),
		sessionTTL: min(sessionTTL, paseo.SessionTTL-clockSkewBudget)}, nil
}

func (c *Creator) SetPaseoLink(link *PaseoLink) { c.paseoLink = link }

type PaseoRoute struct {
	Endpoint  string `json:"endpoint"`
	Grant     string `json:"grant"`
	ExpiresAt int64  `json:"expiresAt"`
}

type paseoTarget struct {
	snapshot environment.Container
	endpoint string
	pod      environment.ResidentPod
	serverID string
	remote   *paseo.RemoteTarget
}

// observeTarget selects a writer using read-only observations. The caller
// rechecks the accepted snapshot after reading credentials.
func (s *PaseoLink) observeTarget(ctx context.Context, id string) (paseoTarget, error) {
	container, err := s.env.Get(ctx, id)
	if errors.Is(err, apperr.ErrNotFound) {
		return paseoTarget{}, paseoError(PaseoUnknownWorker, err)
	}
	if err != nil {
		return paseoTarget{}, paseoError(PaseoTemporary, err)
	}
	if container.Status != environment.StatusRunning {
		return paseoTarget{}, paseoError(PaseoTargetUnavailable, nil)
	}
	var refs environment.K8sRefs
	if json.Unmarshal([]byte(container.K8sRefsJSON), &refs) != nil || !refs.Complete || refs.Service != id {
		return paseoTarget{}, paseoError(PaseoTargetUnavailable, nil)
	}
	if refs.UnsupportedPaseoMode() {
		return paseoTarget{}, paseoError(PaseoMaintenance, nil)
	}
	if refs.Combination == nil || refs.Combination.PaseoLinkVersion != paseo.RemoteLinkVersion {
		return paseoTarget{}, paseoError(PaseoTargetChanged, nil)
	}
	observation, err := s.env.ObserveResident(ctx, id, "", false)
	if errors.Is(err, environment.ErrObjectNotFound) || errors.Is(err, environment.ErrConflict) || errors.Is(err, apperr.ErrConflict) {
		return paseoTarget{}, paseoError(PaseoTargetChanged, err)
	}
	if err != nil {
		return paseoTarget{}, paseoError(PaseoTemporary, err)
	}
	pod, ok := observation.CurrentPod()
	if !ok || observation.Revision != container.DesiredRevision {
		return paseoTarget{}, paseoError(PaseoTargetChanged, nil)
	}
	dns := paseo.ServiceDNS(id, s.namespace)
	if !paseo.ValidServerID(refs.PaseoServerID) {
		return paseoTarget{}, paseoError(PaseoTargetChanged, nil)
	}
	fingerprint, err := s.env.ConnectionPaseoExecutionFingerprint(ctx, id, refs.Deployment)
	if errors.Is(err, environment.ErrObjectNotFound) || errors.Is(err, environment.ErrSpecDrift) || errors.Is(err, environment.ErrConflict) {
		return paseoTarget{}, paseoError(PaseoTargetChanged, err)
	}
	if err != nil || fingerprint == "" {
		return paseoTarget{}, paseoError(PaseoTemporary, err)
	}
	return paseoTarget{snapshot: container, endpoint: "wss://" + net.JoinHostPort(dns, strconv.Itoa(paseo.LinkPort)), pod: pod, serverID: refs.PaseoServerID,
		remote: &paseo.RemoteTarget{Revision: observation.Revision, CertFingerprint256: fingerprint}}, nil
}

// PaseoVhostRoute checks the accepted mode before choosing an upstream.
func PaseoVhostRoute(ctx context.Context, env *environment.Service, namespace, suffix, id string, remoteEnabled bool) (string, bool, error) {
	container, err := env.Get(ctx, id)
	if errors.Is(err, apperr.ErrNotFound) {
		return "", false, paseoError(PaseoUnknownWorker, err)
	}
	if err != nil {
		return "", false, paseoError(PaseoTemporary, err)
	}
	var refs environment.K8sRefs
	if json.Unmarshal([]byte(container.K8sRefsJSON), &refs) != nil || refs.UnsupportedPaseoMode() {
		return "", false, paseoError(PaseoMaintenance, nil)
	}
	if container.Status != environment.StatusRunning || !refs.Complete || refs.Service != id {
		return "", false, paseoError(PaseoTargetUnavailable, nil)
	}
	if refs.Combination != nil && refs.Combination.PaseoLinkVersion == paseo.RemoteLinkVersion {
		if !remoteEnabled {
			return "", false, paseoError(PaseoTargetUnavailable, nil)
		}
		return "", true, nil
	}
	// A rollback must restore both the original route and the retained identity.
	if refs.PaseoServerID != "" {
		serverID, err := observeLegacyServerID(ctx, env, container, suffix)
		if err != nil || serverID != refs.PaseoServerID {
			return "", false, paseoError(PaseoTargetUnavailable, err)
		}
	}
	return net.JoinHostPort(paseo.ServiceDNS(id, namespace), "6767"), false, nil
}

func confirmPaseoSnapshot(ctx context.Context, env *environment.Service, before environment.Container) error {
	after, err := env.Get(ctx, before.ID)
	switch {
	case errors.Is(err, apperr.ErrNotFound):
		return paseoError(PaseoTargetChanged, err)
	case err != nil:
		return paseoError(PaseoTemporary, err)
	case before.DesiredRevision != after.DesiredRevision, before.Status != after.Status, before.K8sRefsJSON != after.K8sRefsJSON:
		return paseoError(PaseoTargetChanged, nil)
	}
	return nil
}

func (s *PaseoLink) currentGrant(ctx context.Context, id, purpose string) (paseoTarget, paseo.Grant, string, error) {
	target, err := s.observeTarget(ctx, id)
	if err != nil {
		return target, paseo.Grant{}, "", err
	}
	password, secretUID, err := s.env.ConnectionPasswordGeneration(ctx, id)
	if errors.Is(err, environment.ErrObjectNotFound) || errors.Is(err, environment.ErrConflict) || errors.Is(err, environment.ErrSpecDrift) || (err == nil && secretUID == "") {
		return target, paseo.Grant{}, "", paseoError(PaseoRevoked, err)
	}
	if err != nil {
		return target, paseo.Grant{}, "", paseoError(PaseoTemporary, err)
	}
	owner, err := s.accounts.ResourceOwner(ctx, "containers", id)
	if errors.Is(err, apperr.ErrNotFound) || errors.Is(err, apperr.ErrConflict) || (err == nil && owner == "") {
		return target, paseo.Grant{}, "", paseoError(PaseoRevoked, err)
	}
	if err != nil {
		return target, paseo.Grant{}, "", paseoError(PaseoTemporary, err)
	}
	account, err := s.accounts.GetAccount(ctx, owner)
	if errors.Is(err, apperr.ErrNotFound) || (err == nil && (!account.Enabled || account.Revision < 1)) {
		return target, paseo.Grant{}, "", paseoError(PaseoRevoked, err)
	}
	if err != nil {
		return target, paseo.Grant{}, "", paseoError(PaseoTemporary, err)
	}
	if err := confirmPaseoSnapshot(ctx, s.env, target.snapshot); err != nil {
		return target, paseo.Grant{}, "", err
	}
	var permissions []string
	switch purpose {
	case "session":
		permissions = paseo.OwnerPermissions()
	case "schedule":
		permissions = paseo.SchedulePermissions()
	case "hub":
		permissions = paseo.HubPermissions()
	default:
		return target, paseo.Grant{}, "", paseoError(PaseoRevoked, nil)
	}
	grant := paseo.Grant{Version: 1, RemoteTarget: target.remote, WorkerID: id, PodUID: target.pod.UID, ServerID: target.serverID, PrincipalID: owner,
		Permissions: permissions, Purpose: purpose, OwnerID: owner, OwnerRevision: account.Revision, PasswordSecretUID: secretUID}
	return target, grant, password, nil
}

func (s *PaseoLink) sign(endpoint string, grant paseo.Grant) (PaseoRoute, error) {
	grant.ExpiresAt = time.Now().Add(s.sessionTTL).UnixMilli()
	token, err := paseo.SignGrant(s.private, grant)
	return PaseoRoute{Endpoint: endpoint, Grant: token, ExpiresAt: grant.ExpiresAt}, err
}

func (s *PaseoLink) AdmitRemote(ctx context.Context, host, password string) (PaseoRoute, error) {
	id, ok := paseo.WorkerID(host, s.suffix)
	if !ok {
		return PaseoRoute{}, paseoError(PaseoUnknownWorker, nil)
	}
	target, grant, current, err := s.currentGrant(ctx, id, "session")
	if err != nil {
		return PaseoRoute{}, err
	}
	want, got := sha256.Sum256([]byte(current)), sha256.Sum256([]byte(password))
	if subtle.ConstantTimeCompare(want[:], got[:]) != 1 {
		return PaseoRoute{}, paseoError(PaseoInvalidCredentials, nil)
	}
	grant.LeaseID = paseo.NewLeaseID()
	return s.sign(target.endpoint, grant)
}

// ListScheduleHosts is candidate discovery for schedules and Hub; only admission can authorize a Ready Pod.
func (s *PaseoLink) ListScheduleHosts(ctx context.Context) ([]string, error) {
	workers, err := s.env.List(ctx)
	if err != nil {
		return nil, paseoError(PaseoTemporary, err)
	}
	hosts := make([]string, 0)
	for _, worker := range workers {
		if worker.Status != environment.StatusRunning {
			continue
		}
		host := worker.ID + "." + s.suffix
		if _, ok := paseo.WorkerID(host, s.suffix); !ok {
			continue
		}
		var refs environment.K8sRefs
		if json.Unmarshal([]byte(worker.K8sRefsJSON), &refs) == nil && refs.Combination != nil &&
			refs.Combination.PaseoLinkVersion == paseo.RemoteLinkVersion {
			hosts = append(hosts, host)
		}
	}
	return hosts, nil
}

func (s *PaseoLink) AdmitSchedule(ctx context.Context, host string) (PaseoRoute, error) {
	return s.admitBackground(ctx, host, "schedule")
}

func (s *PaseoLink) AdmitHub(ctx context.Context, host string) (PaseoRoute, error) {
	return s.admitBackground(ctx, host, "hub")
}

func (s *PaseoLink) admitBackground(ctx context.Context, host, purpose string) (PaseoRoute, error) {
	id, ok := paseo.WorkerID(host, s.suffix)
	if !ok {
		return PaseoRoute{}, paseoError(PaseoUnknownWorker, nil)
	}
	target, grant, _, err := s.currentGrant(ctx, id, purpose)
	if err != nil {
		return PaseoRoute{}, err
	}
	grant.LeaseID = paseo.NewLeaseID()
	return s.sign(target.endpoint, grant)
}

func (s *PaseoLink) validateLease(ctx context.Context, old paseo.Grant) (paseoTarget, error) {
	target, grant, _, err := s.currentGrant(ctx, old.WorkerID, old.Purpose)
	if err != nil {
		return target, err
	}
	if grant.OwnerID != old.OwnerID || grant.OwnerRevision != old.OwnerRevision || grant.PasswordSecretUID != old.PasswordSecretUID || !slices.Equal(grant.Permissions, old.Permissions) || time.Now().UnixMilli() >= old.ExpiresAt {
		return target, paseoError(PaseoRevoked, nil)
	}
	if grant.PodUID != old.PodUID || grant.ServerID != old.ServerID || *grant.RemoteTarget != *old.RemoteTarget {
		return target, paseoError(PaseoTargetChanged, nil)
	}
	return target, nil
}

func (s *PaseoLink) RenewRemote(ctx context.Context, token string) (PaseoRoute, error) {
	old, err := paseo.VerifySessionGrant(s.public, token, time.Now())
	return s.renewLease(ctx, old, err)
}

func (s *PaseoLink) RenewSchedule(ctx context.Context, token string) (PaseoRoute, error) {
	old, err := paseo.VerifyScheduleGrant(s.public, token, time.Now())
	return s.renewLease(ctx, old, err)
}

func (s *PaseoLink) RenewHub(ctx context.Context, token string) (PaseoRoute, error) {
	old, err := paseo.VerifyHubGrant(s.public, token, time.Now())
	return s.renewLease(ctx, old, err)
}

func (s *PaseoLink) renewLease(ctx context.Context, old paseo.Grant, err error) (PaseoRoute, error) {
	if err != nil || old.RemoteTarget == nil {
		return PaseoRoute{}, paseoError(PaseoRevoked, err)
	}
	target, err := s.validateLease(ctx, old)
	if err != nil {
		return PaseoRoute{}, err
	}
	old.RemoteTarget = target.remote
	return s.sign(target.endpoint, old)
}
