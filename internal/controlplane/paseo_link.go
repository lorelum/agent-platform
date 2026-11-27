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

// PaseoRuntime calls the authenticated worker IPC channel only when its current
// snapshot is bound to the requested UID. The worker repeats the UID check.
type PaseoRuntime interface {
	CallPaseo(ctx context.Context, id, podUID, method string, params any) (json.RawMessage, error)
}

type PaseoAccountStore interface {
	ResourceOwner(context.Context, string, string) (string, error)
	GetAccount(context.Context, string) (accounts.User, error)
}

type PaseoLink struct {
	env                     *environment.Service
	accounts                PaseoAccountStore
	runtime                 PaseoRuntime
	suffix, namespace       string
	private                 ed25519.PrivateKey
	public                  ed25519.PublicKey
	sessionTTL, resourceTTL time.Duration
}

func NewPaseoLink(env *environment.Service, accounts PaseoAccountStore, runtime PaseoRuntime, namespace, suffix string, private ed25519.PrivateKey, sessionTTL, resourceTTL time.Duration) (*PaseoLink, error) {
	if env == nil || accounts == nil || runtime == nil || namespace == "" || suffix == "" || len(private) != ed25519.PrivateKeySize ||
		sessionTTL <= 0 || sessionTTL > paseo.SessionTTL || resourceTTL <= 0 || resourceTTL > paseo.ResourceTTL {
		return nil, fmt.Errorf("invalid central Paseo configuration: %w", apperr.ErrInvalid)
	}
	// The central and worker verifiers measure remaining time on their own clocks.
	const clockSkewBudget = time.Second
	return &PaseoLink{env: env, accounts: accounts, runtime: runtime, namespace: namespace, suffix: suffix,
		private: private, public: private.Public().(ed25519.PublicKey),
		sessionTTL:  min(sessionTTL, paseo.SessionTTL-clockSkewBudget),
		resourceTTL: min(resourceTTL, paseo.ResourceTTL-clockSkewBudget)}, nil
}

func (c *Creator) SetPaseoLink(link *PaseoLink) { c.paseoLink = link }

type PaseoRoute struct {
	Endpoint  string `json:"endpoint"`
	Grant     string `json:"grant"`
	ExpiresAt int64  `json:"expiresAt"`
}

type paseoTarget struct {
	mode     string
	endpoint string
	pod      environment.ResidentPod
	serverID string
}

func (s *PaseoLink) lock(ctx context.Context, id string) (func(), error) {
	wait, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
	defer cancel()
	unlock, err := s.env.WaitLock(wait, id)
	if err != nil {
		return nil, paseoError(PaseoTemporary, err)
	}
	return unlock, nil
}

// targetLocked is the single route decision, independent of the caller's auth.
// In particular, an accepted central target can never fall back to :6767.
func (s *PaseoLink) targetLocked(ctx context.Context, id string) (paseoTarget, error) {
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
	observation, err := s.env.ObserveResident(ctx, id, "", false)
	if errors.Is(err, environment.ErrObjectNotFound) || errors.Is(err, environment.ErrConflict) || errors.Is(err, apperr.ErrConflict) {
		return paseoTarget{}, paseoError(PaseoTargetChanged, err)
	}
	if err != nil {
		return paseoTarget{}, paseoError(PaseoTemporary, err)
	}
	pod, ok := observation.CurrentPod()
	if !ok {
		return paseoTarget{}, paseoError(PaseoTargetChanged, nil)
	}
	dns := paseo.ServiceDNS(id, s.namespace)
	if refs.Combination == nil || refs.Combination.PaseoLinkVersion == "" {
		return paseoTarget{endpoint: net.JoinHostPort(dns, "6767"), pod: pod}, nil
	}
	if refs.Combination.PaseoLinkVersion != paseo.LinkVersion || !paseo.ValidServerID(refs.PaseoServerID) {
		return paseoTarget{}, paseoError(PaseoTargetChanged, nil)
	}
	data, err := s.runtime.CallPaseo(ctx, id, pod.UID, "paseo/inspect", struct {
		PodUID string `json:"expectedPodUID"`
	}{pod.UID})
	if err != nil {
		return paseoTarget{}, paseoError(PaseoTemporary, err)
	}
	var inspect struct {
		ServerID    string `json:"serverId"`
		LinkVersion string `json:"linkVersion"`
		Ready       bool   `json:"ready"`
	}
	if json.Unmarshal(data, &inspect) != nil || inspect.ServerID != refs.PaseoServerID || inspect.LinkVersion != paseo.LinkVersion || !inspect.Ready {
		return paseoTarget{}, paseoError(PaseoTargetChanged, nil)
	}
	return paseoTarget{mode: paseo.LinkVersion, endpoint: "https://" + net.JoinHostPort(dns, strconv.Itoa(paseo.LinkPort)), pod: pod, serverID: inspect.ServerID}, nil
}

// VhostRoute returns a fixed legacy Service address or the central route flag.
func (s *PaseoLink) VhostRoute(ctx context.Context, id string) (string, bool, error) {
	unlock, err := s.lock(ctx, id)
	if err != nil {
		return "", false, err
	}
	defer unlock()
	target, err := s.targetLocked(ctx, id)
	return target.endpoint, target.mode == paseo.LinkVersion, err
}

func (s *PaseoLink) currentGrant(ctx context.Context, id, purpose string) (paseoTarget, paseo.Grant, string, error) {
	target, err := s.targetLocked(ctx, id)
	if err != nil {
		return target, paseo.Grant{}, "", err
	}
	if target.mode != paseo.LinkVersion {
		return target, paseo.Grant{}, "", paseoError(PaseoTargetChanged, nil)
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
	grant := paseo.Grant{Version: 1, WorkerID: id, PodUID: target.pod.UID, ServerID: target.serverID, PrincipalID: owner,
		Permissions: []string{}, Purpose: purpose, OwnerID: owner, OwnerRevision: account.Revision, PasswordSecretUID: secretUID}
	if purpose == "session" {
		grant.Permissions = paseo.OwnerPermissions()
	}
	return target, grant, password, nil
}

func (s *PaseoLink) sign(endpoint string, grant paseo.Grant) (PaseoRoute, error) {
	ttl := s.resourceTTL
	if grant.Purpose == "session" {
		ttl = s.sessionTTL
	}
	grant.ExpiresAt = time.Now().Add(ttl).UnixMilli()
	token, err := paseo.SignGrant(s.private, grant)
	return PaseoRoute{Endpoint: endpoint, Grant: token, ExpiresAt: grant.ExpiresAt}, err
}

func (s *PaseoLink) Admit(ctx context.Context, host, password string) (PaseoRoute, error) {
	id, ok := paseo.WorkerID(host, s.suffix)
	if !ok {
		return PaseoRoute{}, paseoError(PaseoUnknownWorker, nil)
	}
	unlock, err := s.lock(ctx, id)
	if err != nil {
		return PaseoRoute{}, err
	}
	defer unlock()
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

func (s *PaseoLink) ResolveRoute(ctx context.Context, host, purpose string) (PaseoRoute, error) {
	if purpose != "download" && purpose != "preview" {
		return PaseoRoute{}, paseoError(PaseoInvalidRequest, nil)
	}
	id, ok := paseo.WorkerID(host, s.suffix)
	if !ok {
		return PaseoRoute{}, paseoError(PaseoUnknownWorker, nil)
	}
	unlock, err := s.lock(ctx, id)
	if err != nil {
		return PaseoRoute{}, err
	}
	defer unlock()
	target, grant, _, err := s.currentGrant(ctx, id, purpose)
	if err != nil {
		return PaseoRoute{}, err
	}
	return s.sign(target.endpoint, grant)
}

func (s *PaseoLink) validateLeaseLocked(ctx context.Context, old paseo.Grant) (paseoTarget, error) {
	target, grant, _, err := s.currentGrant(ctx, old.WorkerID, "session")
	if err != nil {
		return target, err
	}
	if grant.OwnerID != old.OwnerID || grant.OwnerRevision != old.OwnerRevision || grant.PasswordSecretUID != old.PasswordSecretUID || !slices.Equal(grant.Permissions, old.Permissions) || time.Now().UnixMilli() >= old.ExpiresAt {
		return target, paseoError(PaseoRevoked, nil)
	}
	if grant.PodUID != old.PodUID || grant.ServerID != old.ServerID {
		return target, paseoError(PaseoTargetChanged, nil)
	}
	return target, nil
}

func (s *PaseoLink) Renew(ctx context.Context, token string) (PaseoRoute, error) {
	old, err := paseo.VerifySessionGrant(s.public, token, time.Now())
	if err != nil {
		return PaseoRoute{}, paseoError(PaseoRevoked, err)
	}
	unlock, err := s.lock(ctx, old.WorkerID)
	if err != nil {
		return PaseoRoute{}, err
	}
	defer unlock()
	target, err := s.validateLeaseLocked(ctx, old)
	if err != nil {
		return PaseoRoute{}, err
	}
	return s.sign(target.endpoint, old)
}

func (s *PaseoLink) RestartRuntime(ctx context.Context, token, requestID string, killTerminals bool) error {
	old, err := paseo.VerifySessionGrant(s.public, token, time.Now())
	if err != nil || !slices.Contains(old.Permissions, paseo.ManageDaemon) {
		return paseoError(PaseoRevoked, err)
	}
	unlock, err := s.lock(ctx, old.WorkerID)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := s.validateLeaseLocked(ctx, old); err != nil {
		return err
	}
	data, err := s.runtime.CallPaseo(ctx, old.WorkerID, old.PodUID, "paseo/restart", struct {
		PodUID        string `json:"expectedPodUID"`
		RequestID     string `json:"requestId"`
		KillTerminals bool   `json:"killTerminals"`
	}{old.PodUID, requestID, killTerminals})
	var result struct {
		Accepted bool `json:"accepted"`
	}
	if err != nil || json.Unmarshal(data, &result) != nil || !result.Accepted {
		return paseoError(PaseoTemporary, err)
	}
	s.env.AuditFor(ctx, "container.paseo-restart.accepted", "container:"+old.WorkerID, map[string]any{"owner": old.OwnerID, "podUID": old.PodUID, "killTerminals": killTerminals})
	return nil
}
