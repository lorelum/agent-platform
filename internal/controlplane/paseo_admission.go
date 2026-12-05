package controlplane

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/workerprotocol"
)

var paseoWorkerID = regexp.MustCompile(`^` + environment.PaseoHostnamePrefix + `[a-f0-9]{12}$`)

type paseoAuthority interface {
	ResourceOwner(context.Context, string, string) (string, error)
	GetAccount(context.Context, string) (accounts.User, error)
	NextPaseoEpoch(context.Context) (uint64, error)
	AbsentPaseoWorkers(context.Context, []string) ([]string, error)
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
	epoch             uint64
	observationMu     sync.Mutex
	sequence          uint64
}

func NewPaseoAdmission(ctx context.Context, env *environment.Service, accounts paseoAuthority, credentials paseoCredentials, suffix, namespace string) (*PaseoAdmission, error) {
	if env == nil || accounts == nil || credentials == nil || suffix == "" || namespace == "" {
		return nil, fmt.Errorf("invalid Paseo admission dependencies: %w", apperr.ErrInvalid)
	}
	epoch, err := accounts.NextPaseoEpoch(ctx)
	if err != nil {
		return nil, err
	}
	return &PaseoAdmission{environment: env, accounts: accounts, credentials: credentials, suffix: suffix, namespace: namespace, epoch: epoch}, nil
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

type PaseoObservationVersion struct {
	Epoch    uint64 `json:"epoch"`
	Sequence uint64 `json:"sequence"`
}

type PaseoWorkerSnapshot struct {
	Version PaseoObservationVersion                 `json:"version"`
	Workers map[string]environment.PaseoWorkerState `json:"workers"`
}

type PaseoPurgeObservation struct {
	Version   PaseoObservationVersion `json:"version"`
	WorkerIDs []string                `json:"workerIds"`
}

// Read lightweight lifecycle and Pod observations in sequence order. Network
// authentication and bridge probes run before entering this section.
func (s *PaseoAdmission) beginObservation() PaseoObservationVersion {
	s.observationMu.Lock()
	s.sequence++
	return PaseoObservationVersion{Epoch: s.epoch, Sequence: s.sequence}
}

type PaseoAdmissionResult struct {
	WorkerID            string                         `json:"workerId"`
	Version             PaseoObservationVersion        `json:"version"`
	Revision            uint64                         `json:"revision"`
	ServerID            string                         `json:"serverId"`
	Target              PaseoExecutionTarget           `json:"target"`
	TerminalURL         string                         `json:"terminalUrl,omitempty"`
	WorkerSkillsVersion string                         `json:"workerSkillsVersion,omitempty"`
	WorkerProviders     []string                       `json:"workerProviders"`
	CustomOMPAgents     []agentconfig.CustomOMPSummary `json:"customOmpAgents,omitempty"`
	Permissions         []string                       `json:"permissions"`
}

type paseoPrincipal struct {
	Owner         string `json:"owner"`
	OwnerRevision int64  `json:"ownerRevision"`
	PasswordUID   string `json:"passwordUid"`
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
	serverID      string
	target        PaseoExecutionTarget
	terminalURL   string
	skillsVersion string
	custom        []agentconfig.CustomOMPSummary
}

// PurgedWorkers confirms permanent absence before Central deletes local data.
func (s *PaseoAdmission) PurgedWorkers(ctx context.Context, ids []string) (PaseoPurgeObservation, error) {
	if len(ids) == 0 || len(ids) > 1024 {
		return PaseoPurgeObservation{}, paseoFailure("invalid_request")
	}
	for _, id := range ids {
		if !paseoWorkerID.MatchString(id) {
			return PaseoPurgeObservation{}, paseoFailure("invalid_request")
		}
	}
	version := s.beginObservation()
	defer s.observationMu.Unlock()
	purged, err := s.accounts.AbsentPaseoWorkers(ctx, ids)
	if err != nil {
		return PaseoPurgeObservation{}, paseoCheckFailure("worker_lookup", err)
	}
	return PaseoPurgeObservation{Version: version, WorkerIDs: purged}, nil
}

func (s *PaseoAdmission) WorkerStateChanges() (lifecycle, pods <-chan struct{}) {
	return s.environment.PaseoStateChanges()
}

func (s *PaseoAdmission) WorkerStates(ctx context.Context) (PaseoWorkerSnapshot, error) {
	version := s.beginObservation()
	defer s.observationMu.Unlock()
	states, err := s.environment.PaseoWorkerStates(ctx)
	if err != nil {
		return PaseoWorkerSnapshot{}, err
	}
	for id := range states {
		if !paseoWorkerID.MatchString(id) {
			delete(states, id)
		}
	}
	return PaseoWorkerSnapshot{Version: version, Workers: states}, nil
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

func (s *PaseoAdmission) current(ctx context.Context, before *environment.Container, refs *environment.K8sRefs, principal paseoPrincipal, customOMP, skills bool) (paseoWorkerEvidence, error) {
	var worker paseoWorkerEvidence
	start := time.Now()
	var identityElapsed, targetElapsed, principalRecheckElapsed time.Duration
	defer func() {
		slog.DebugContext(ctx, "Paseo admission target timing", "identity", identityElapsed, "target", targetElapsed,
			"principal_recheck", principalRecheckElapsed)
	}()
	serverID, err := s.credentials.ReadPaseoServerID(ctx, before.ID)
	identityElapsed = time.Since(start)
	if err != nil {
		return worker, paseoCheckFailure("server_identity", err)
	}
	if serverID == "" {
		return worker, paseoRejection(PaseoTargetUnavailable, "server_identity", "missing_or_invalid")
	}
	dns := refs.Service + "." + s.namespace + ".svc.cluster.local"
	target := PaseoExecutionTarget{URL: "wss://" + net.JoinHostPort(dns, "4601") + workerprotocol.ProcessEndpoint, TLSServerName: dns}
	start = time.Now()
	uid, err := s.environment.VerifiedBridgeWorker(ctx, before, refs, "")
	targetElapsed = time.Since(start)
	if err != nil {
		return worker, paseoCheckFailure("worker_target", err)
	}
	if uid == "" {
		return worker, paseoRejection(PaseoTargetUnavailable, "worker_target", "missing_pod_uid")
	}
	var terminalURL string
	if refs.Combination.WorkerTerminalVersion == "1" && s.environment.WorkerTerminalAvailable(ctx, before.ID, uid, dns) {
		terminalURL = "https://" + net.JoinHostPort(dns, "4602") + "/v1/terminal"
	}
	target.PodUID = uid
	var skillsVersion string
	if skills && s.environment.WorkerSkillsAvailable(ctx, uid, dns) {
		skillsVersion = "1"
	}
	var custom []agentconfig.CustomOMPSummary
	if customOMP {
		custom, err = s.projectedCustomOMP(ctx, before.ID, target)
		if err != nil {
			slog.DebugContext(ctx, "Custom OMP catalog not advertised", "worker", before.ID, "err", err)
		}
	}
	// Principal and capability probes can call Central recursively. Finish them
	// before rechecking the lifecycle and Pod evidence in Admit.
	start = time.Now()
	latest, _, err := s.principal(ctx, before.ID)
	principalRecheckElapsed = time.Since(start)
	if err != nil {
		return worker, err
	}
	if latest != principal {
		return worker, paseoRejection(PaseoRevoked, "principal_recheck", "changed")
	}
	if err := ctx.Err(); err != nil {
		return worker, paseoCheckFailure("principal_recheck", err)
	}
	return paseoWorkerEvidence{serverID: serverID, target: target, terminalURL: terminalURL, skillsVersion: skillsVersion, custom: custom}, nil
}

func (s *PaseoAdmission) Admit(ctx context.Context, host, password string, capabilities ...string) (PaseoAdmissionResult, error) {
	id, ok := strings.CutSuffix(strings.ToLower(host), "."+s.suffix)
	if !ok || !paseoWorkerID.MatchString(id) {
		return PaseoAdmissionResult{}, paseoFailure(PaseoUnknownWorker)
	}
	start := time.Now()
	var lookupElapsed, principalElapsed time.Duration
	defer func() {
		slog.DebugContext(ctx, "Paseo admission timing", "lookup", lookupElapsed, "principal", principalElapsed, "total", time.Since(start))
	}()
	before, err := s.environment.Get(ctx, id)
	lookupElapsed = time.Since(start)
	if errors.Is(err, apperr.ErrNotFound) {
		return PaseoAdmissionResult{}, paseoFailure(PaseoUnknownWorker)
	}
	if err != nil {
		return PaseoAdmissionResult{}, paseoCheckFailure("worker_lookup", err)
	}
	principalStart := time.Now()
	principal, current, err := s.principal(ctx, id)
	principalElapsed = time.Since(principalStart)
	if err != nil {
		return PaseoAdmissionResult{}, err
	}
	want, got := sha256.Sum256([]byte(current)), sha256.Sum256([]byte(password))
	if subtle.ConstantTimeCompare(want[:], got[:]) != 1 {
		return PaseoAdmissionResult{}, paseoFailure(PaseoInvalidCredentials)
	}
	refs, providers, err := paseoWorkerRefs(&before)
	if err != nil {
		return PaseoAdmissionResult{}, err
	}
	_, hasOMP := refs.Combination.Agents["omp"]
	customOMP := hasOMP && refs.Combination.CustomOMPVersion == "1" && slices.Contains(capabilities, "custom-omp/1")
	skills := refs.Combination.WorkerSkillsVersion == "1" && slices.Contains(capabilities, "worker-skills/1")
	worker, err := s.current(ctx, &before, refs, principal, customOMP, skills)
	if err != nil {
		return PaseoAdmissionResult{}, err
	}
	if len(worker.custom) != 0 {
		providers = append([]string{agentconfig.CustomOMPProvider}, providers...)
	}
	// WorkerOps can call Central while CP holds a lifecycle operation lock.
	// Compare the durable status revision and current authenticated Pod without
	// taking that lock, at the same ordering point used by the Worker stream.
	version := s.beginObservation()
	defer s.observationMu.Unlock()
	after, err := s.environment.Get(ctx, id)
	if errors.Is(err, apperr.ErrNotFound) {
		return PaseoAdmissionResult{}, paseoRejection(PaseoTargetChanged, "worker_recheck", "not_found")
	}
	if err != nil {
		return PaseoAdmissionResult{}, paseoCheckFailure("worker_recheck", err)
	}
	if after.Status != before.Status || after.PaseoRevision != before.PaseoRevision ||
		after.DesiredRevision != before.DesiredRevision || after.K8sRefsJSON != before.K8sRefsJSON {
		return PaseoAdmissionResult{}, paseoRejection(PaseoTargetChanged, "worker_recheck", "changed")
	}
	if uid := s.environment.HealthyPaseoPodUID(id); uid == "" {
		return PaseoAdmissionResult{}, paseoRejection(PaseoTargetUnavailable, "worker_recheck", "pod_unavailable")
	} else if uid != worker.target.PodUID {
		return PaseoAdmissionResult{}, paseoRejection(PaseoTargetChanged, "worker_recheck", "changed")
	}
	return PaseoAdmissionResult{
		WorkerID:            id,
		Version:             version,
		Revision:            after.PaseoRevision,
		ServerID:            worker.serverID,
		Target:              worker.target,
		TerminalURL:         worker.terminalURL,
		WorkerSkillsVersion: worker.skillsVersion,
		WorkerProviders:     providers,
		CustomOMPAgents:     worker.custom,
		Permissions:         []string{"daemon.read", "daemon.manage", "tunnel.manage", "access.manage", "workspace.read", "workspace.write", "workspace.manage", "automation.manage", "hub.execute"},
	}, nil
}

func (s *PaseoAdmission) projectedCustomOMP(ctx context.Context, id string, target PaseoExecutionTarget) ([]agentconfig.CustomOMPSummary, error) {
	source, ok := s.accounts.(customOMPSource)
	if !ok {
		return nil, nil
	}
	bundles, err := source.CustomOMPBundles(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(bundles) == 0 {
		return nil, nil
	}
	mounted, err := s.environment.WorkerCustomOMPDigests(ctx, target.PodUID, target.TLSServerName)
	if err != nil {
		return nil, err
	}
	return matchProjectedCustomOMP(bundles, mounted)
}

func matchProjectedCustomOMP(bundles []agentconfig.CustomOMPBundle, mounted []string) ([]agentconfig.CustomOMPSummary, error) {
	var custom []agentconfig.CustomOMPSummary
	for _, bundle := range bundles {
		encoded, err := json.Marshal(bundle)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(mounted, fmt.Sprintf("%x", sha256.Sum256(encoded))) {
			continue
		}
		info, err := bundle.Summary()
		if err != nil {
			return nil, err
		}
		custom = append(custom, info)
	}
	return custom, nil
}
