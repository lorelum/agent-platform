package sandbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

const (
	defaultPollInterval           = time.Second
	readyPollInterval             = 5 * time.Second
	defaultUnresolvedPollInterval = 30 * time.Second
	defaultUnresolvedWindow       = 30 * time.Second
	defaultProvisionConcurrency   = 4
	defaultCleanupConcurrency     = 4
	gracefulStopBudget            = 3 * time.Second
	defaultGatewayCallTimeout     = 10 * time.Second
	defaultGatewayCleanupTimeout  = 2 * time.Second
)

// Options configures the Sandbox domain service.
type Options struct {
	TimeLimits             TimeLimits
	GlobalMaxActive        int
	GlobalMaxQueued        int
	Callers                []CallerPolicy
	Templates              []TemplateSpec
	InternetEnabled        bool
	Gateway                GatewayAuthorizer
	GatewayClusterIP       string
	GatewayCallTimeout     time.Duration
	PollInterval           time.Duration
	UnresolvedPollInterval time.Duration
	UnresolvedWindow       time.Duration
	ProvisionConcurrency   int
	CleanupConcurrency     int
	Logger                 *slog.Logger
	Now                    func() time.Time
}

// Service owns Sandbox admission, queries, cancellation, bounded periodic
// scheduling, per-ID single-writer external execution, gateway authorization
// lifecycle, and cleanup.
type Service struct {
	timeLimits TimeLimits
	store      Store
	runtime    Runtime
	gateway    GatewayAuthorizer
	logger     *slog.Logger
	nowFn      func() time.Time

	globalMaxActive    int
	globalMaxQueued    int
	internetEnabled    bool
	gatewayClusterIP   string
	gatewayCallTimeout time.Duration
	callers            map[string]CallerPolicy
	templates          map[string]TemplateSpec
	templateOrder      []string

	pollInterval           time.Duration
	unresolvedPollInterval time.Duration
	unresolvedWindow       time.Duration

	provisionSem chan struct{}
	cleanupSem   chan struct{}
	nudgeCh      chan struct{}

	mu             sync.Mutex
	inFlight       map[string]struct{}
	activeAttempts map[string]struct{}
	lastChecked    map[string]time.Time
	wg             sync.WaitGroup
}

type TimeLimits struct {
	MaxTTLSeconds         int
	MaxExecTimeoutSeconds int
}

func (l TimeLimits) Validate() error {
	if l.MaxTTLSeconds < DefaultMaxTTLSeconds || l.MaxTTLSeconds > MaxTTLSeconds {
		return errors.New("sandbox MAX_TTL_SECONDS must be in 7200..28800")
	}
	if l.MaxExecTimeoutSeconds < daemonv1.LegacyExecMaxTimeoutSeconds || l.MaxExecTimeoutSeconds > daemonv1.ExecMaxTimeoutSeconds || l.MaxExecTimeoutSeconds > l.MaxTTLSeconds {
		return errors.New("sandbox MAX_EXEC_TIMEOUT_SECONDS must be in 3600..25200 and not exceed MAX_TTL_SECONDS")
	}
	return nil
}

// New constructs a Sandbox Service wired to narrow Store and Runtime ports.
func New(store Store, runtime Runtime, opts Options) (*Service, error) {
	if store == nil {
		return nil, errors.New("sandbox service requires a non-nil Store")
	}
	if runtime == nil {
		return nil, errors.New("sandbox service requires a non-nil Runtime")
	}
	if opts.TimeLimits == (TimeLimits{}) {
		opts.TimeLimits = TimeLimits{DefaultMaxTTLSeconds, daemonv1.LegacyExecMaxTimeoutSeconds}
	}
	if err := opts.TimeLimits.Validate(); err != nil {
		return nil, err
	}
	if opts.GlobalMaxActive < 0 || opts.GlobalMaxQueued < 0 {
		return nil, errors.New("sandbox global limits must be non-negative")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = defaultPollInterval
	}
	unresolvedPoll := opts.UnresolvedPollInterval
	if unresolvedPoll <= 0 {
		unresolvedPoll = defaultUnresolvedPollInterval
	}
	unresolvedWin := opts.UnresolvedWindow
	if unresolvedWin <= 0 {
		unresolvedWin = defaultUnresolvedWindow
	}
	provConc := opts.ProvisionConcurrency
	if provConc <= 0 {
		provConc = defaultProvisionConcurrency
	}
	cleanConc := opts.CleanupConcurrency
	if cleanConc <= 0 {
		cleanConc = defaultCleanupConcurrency
	}
	gwTimeout := opts.GatewayCallTimeout
	if gwTimeout <= 0 {
		gwTimeout = defaultGatewayCallTimeout
	}

	callers := make(map[string]CallerPolicy, len(opts.Callers))
	for _, c := range opts.Callers {
		if c.Gateway != nil {
			modelsCopy := append([]string(nil), c.Gateway.Models...)
			sort.Strings(modelsCopy)
			c.Gateway = &CallerGatewayPolicy{
				Models:        modelsCopy,
				MaxRequests:   c.Gateway.MaxRequests,
				MaxConcurrent: c.Gateway.MaxConcurrent,
			}
		}
		callers[c.CallerID] = c
	}
	templates := make(map[string]TemplateSpec, len(opts.Templates))
	names := make([]string, 0, len(opts.Templates))
	for _, t := range opts.Templates {
		t.DefaultEnv = cloneStringMap(t.DefaultEnv)
		if t.DefaultNetwork == "" {
			t.DefaultNetwork = NetworkNone
		}
		templates[t.Name] = t
		names = append(names, t.Name)
	}
	sort.Strings(names)

	return &Service{
		store:                  store,
		runtime:                runtime,
		gateway:                opts.Gateway,
		logger:                 logger,
		nowFn:                  nowFn,
		globalMaxActive:        opts.GlobalMaxActive,
		globalMaxQueued:        opts.GlobalMaxQueued,
		timeLimits:             opts.TimeLimits,
		internetEnabled:        opts.InternetEnabled,
		gatewayClusterIP:       opts.GatewayClusterIP,
		gatewayCallTimeout:     gwTimeout,
		callers:                callers,
		templates:              templates,
		templateOrder:          names,
		pollInterval:           poll,
		unresolvedPollInterval: unresolvedPoll,
		unresolvedWindow:       unresolvedWin,
		provisionSem:           make(chan struct{}, provConc),
		cleanupSem:             make(chan struct{}, cleanConc),
		nudgeCh:                make(chan struct{}, 1),
		inFlight:               make(map[string]struct{}),
		activeAttempts:         make(map[string]struct{}),
		lastChecked:            make(map[string]time.Time),
	}, nil
}

func cloneStringMap(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func (s *Service) now() time.Time { return s.nowFn().UTC() }

func (s *Service) modelCapabilityEnabled() bool {
	return s.gateway != nil && s.gatewayClusterIP != ""
}

// authorizeNetwork enforces the single shared permission check across Capabilities,
// new Create requests, dequeue, and provisioning:
// internet deployment flag -> model deployment capability -> caller permissions.
func (s *Service) authorizeNetwork(callerID, network string) (CallerPolicy, error) {
	caller, ok := s.callers[callerID]
	if !ok {
		return CallerPolicy{}, ErrCapabilityForbidden
	}
	if !daemonv1.IsValidNetwork(network) {
		return CallerPolicy{}, invalidArg("invalid network")
	}
	if daemonv1.NetworkRequiresInternet(network) && !s.internetEnabled {
		return CallerPolicy{}, ErrInternetCapabilityDisabled
	}
	if daemonv1.NetworkRequiresGateway(network) && !s.modelCapabilityEnabled() {
		return CallerPolicy{}, ErrModelCapabilityDisabled
	}
	if daemonv1.NetworkRequiresInternet(network) && !caller.AllowInternet {
		return CallerPolicy{}, ErrCapabilityForbidden
	}
	if daemonv1.NetworkRequiresGateway(network) && caller.Gateway == nil {
		return CallerPolicy{}, ErrCapabilityForbidden
	}
	return caller, nil
}

// Both provisioning and new credential deliveries require the original grant
// and current permission for every capability of the sandbox network.
func (s *Service) authorizeExistingNetwork(rec *Sandbox) (*CallerGatewayPolicy, error) {
	caller, err := s.authorizeNetwork(rec.CallerID, rec.Network)
	if err != nil {
		return nil, err
	}
	if !daemonv1.NetworkRequiresGateway(rec.Network) {
		return nil, nil
	}
	if ComputeGatewayPolicyFingerprint(caller.Gateway) != rec.GatewayPolicyFingerprint {
		return nil, ErrCapabilityForbidden
	}
	return caller.Gateway, nil
}

func (s *Service) gatewayCleanupTimeout() time.Duration {
	if s.gatewayCallTimeout < defaultGatewayCleanupTimeout {
		return s.gatewayCallTimeout
	}
	return defaultGatewayCleanupTimeout
}

func newGatewayToken() (token string, tokenSHA256 string, err error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", fmt.Errorf("generate sandbox gateway token: %w", err)
	}
	token = hex.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(token))
	return token, hex.EncodeToString(sum[:]), nil
}

func (s *Service) nudge() {
	select {
	case s.nudgeCh <- struct{}{}:
	default:
	}
}

// Capabilities returns the caller-scoped capabilities view (zero external calls).
func (s *Service) Capabilities(callerID string) (CapabilitiesView, error) {
	caller, ok := s.callers[callerID]
	if !ok {
		return CapabilitiesView{}, ErrCapabilityForbidden
	}
	modelEnabled := s.modelCapabilityEnabled() && caller.Gateway != nil
	allowedNetworks := make([]string, 0, 4)
	for _, netMode := range []string{NetworkNone, NetworkGatewayOnly, NetworkInternet, NetworkInternetGateway} {
		if _, err := s.authorizeNetwork(callerID, netMode); err == nil {
			allowedNetworks = append(allowedNetworks, netMode)
		}
	}
	return CapabilitiesView{
		ContractVersion:        ContractVersion,
		CallerID:               caller.CallerID,
		ModelCapabilityEnabled: modelEnabled,
		AllowedNetworks:        allowedNetworks,
		ResourceProfiles: []ResourceProfile{{
			Name:                ResourceProfileStandard,
			CPUMillis:           StandardCPULimitMillis,
			MemoryMiB:           StandardMemoryLimitMiB,
			EphemeralStorageMiB: StandardEphemeralLimitMiB,
			WorkVolumeMiB:       StandardWorkVolumeMiB,
			DaemonStateMiB:      StandardDaemonStateMiB,
		}},
		Quotas: QuotasView{
			CallerMaxActive: caller.MaxActive,
			CallerMaxQueued: caller.MaxQueued,
			GlobalMaxActive: s.globalMaxActive,
			GlobalMaxQueued: s.globalMaxQueued,
		},
		Limits: LimitsView{
			QueueTimeoutSeconds:           RangeLimit{Default: DefaultQueueTimeoutSeconds, Min: MinQueueTimeoutSeconds, Max: MaxQueueTimeoutSeconds},
			ProvisioningTimeoutSeconds:    RangeLimit{Default: DefaultProvisioningTimeoutSeconds, Min: MinProvisioningTimeoutSeconds, Max: MaxProvisioningTimeoutSeconds},
			IdleTimeoutSeconds:            RangeLimit{Default: DefaultIdleTimeoutSeconds, Min: MinIdleTimeoutSeconds, Max: MaxIdleTimeoutSeconds},
			TTLSeconds:                    RangeLimit{Default: DefaultTTLSeconds, Min: MinTTLSeconds, Max: s.timeLimits.MaxTTLSeconds},
			ExecTimeoutSeconds:            RangeLimit{Default: daemonv1.ExecDefaultTimeoutSeconds, Min: daemonv1.ExecMinTimeoutSeconds, Max: s.timeLimits.MaxExecTimeoutSeconds},
			RetentionHours:                RetentionHours,
			UploadDirCompressedMaxBytes:   UploadDirCompressedMaxBytes,
			UploadDirUncompressedMaxBytes: UploadDirUncompressedMaxBytes,
			UploadFileMaxBytes:            UploadFileMaxBytes,
			ExportUncompressedMaxBytes:    ExportUncompressedMaxBytes,
			ExecStdinMaxBytes:             ExecStdinMaxBytes,
			ExecWaitMaxMs:                 ExecWaitMaxMs,
			LogTotalRetainedMaxBytes:      LogTotalRetainedMaxBytes,
			LogStreamRetainedMaxBytes:     LogStreamRetainedMaxBytes,
			LogSliceMaxBytes:              LogSliceMaxBytes,
		},
	}, nil
}

// ListTemplates returns configured pinned templates in stable sorted order (zero Registry calls).
func (s *Service) ListTemplates() []TemplateSpec {
	out := make([]TemplateSpec, 0, len(s.templateOrder))
	for _, name := range s.templateOrder {
		t := s.templates[name]
		t.DefaultEnv = cloneStringMap(t.DefaultEnv)
		out = append(out, t)
	}
	return out
}

// GetTemplate looks up a single configured pinned template (zero Registry calls).
func (s *Service) GetTemplate(name string) (TemplateSpec, error) {
	t, ok := s.templates[name]
	if !ok {
		return TemplateSpec{}, ErrNotFound
	}
	t.DefaultEnv = cloneStringMap(t.DefaultEnv)
	return t, nil
}

// Create validates and idempotently queues a Sandbox under (callerID, createKey).
// Existing keys are checked first inside the SQLite write transaction using the stored
// original defaults snapshot so template changes or full quotas never break replays.
func (s *Service) Create(ctx context.Context, callerID, createKey string, req CreateRequest) (SandboxView, bool, error) {
	if !IsValidKey(createKey) {
		return SandboxView{}, false, invalidArg("invalid Idempotency-Key")
	}
	if err := req.ValidateSyntax(); err != nil {
		return SandboxView{}, false, err
	}
	stored, created, err := s.store.AcceptSandbox(ctx, AcceptParams{
		CallerID:  callerID,
		CreateKey: createKey,
		Request:   req,
		PrepareNew: func(globalQueued, callerQueued int) (Sandbox, error) {
			if req.TTLSeconds != nil && *req.TTLSeconds > s.timeLimits.MaxTTLSeconds {
				return Sandbox{}, invalidArg("ttlSeconds exceeds deployment limit")
			}
			tmpl, ok := s.templates[req.Template]
			if !ok {
				return Sandbox{}, ErrNotFound
			}
			defaultNet := tmpl.DefaultNetwork
			if defaultNet == "" {
				defaultNet = NetworkNone
			}
			network := defaultNet
			if req.Network != nil {
				network = *req.Network
			}
			caller, err := s.authorizeNetwork(callerID, network)
			if err != nil {
				return Sandbox{}, err
			}
			profile := tmpl.ResourceProfile
			if req.ResourceProfile != nil {
				profile = *req.ResourceProfile
			}
			if profile != ResourceProfileStandard {
				return Sandbox{}, ErrCapabilityForbidden
			}
			if caller.MaxActive <= 0 || s.globalMaxActive <= 0 || caller.MaxQueued <= 0 || s.globalMaxQueued <= 0 {
				return Sandbox{}, ErrQuotaExceeded
			}
			if globalQueued >= s.globalMaxQueued || callerQueued >= caller.MaxQueued {
				return Sandbox{}, ErrQueueFull
			}
			defaults := RequestDefaults{
				ResourceProfile:            tmpl.ResourceProfile,
				Network:                    defaultNet,
				QueueTimeoutSeconds:        DefaultQueueTimeoutSeconds,
				ProvisioningTimeoutSeconds: DefaultProvisioningTimeoutSeconds,
				IdleTimeoutSeconds:         DefaultIdleTimeoutSeconds,
				TTLSeconds:                 DefaultTTLSeconds,
			}
			fp, err := ComputeCreateFingerprint(req, defaults)
			if err != nil {
				return Sandbox{}, err
			}
			queueTimeout := optInt(req.QueueTimeoutSeconds, defaults.QueueTimeoutSeconds)
			provTimeout := optInt(req.ProvisioningTimeoutSeconds, defaults.ProvisioningTimeoutSeconds)
			idleTimeout := optInt(req.IdleTimeoutSeconds, defaults.IdleTimeoutSeconds)
			ttl := optInt(req.TTLSeconds, defaults.TTLSeconds)
			creationID, err := newCreationID()
			if err != nil {
				return Sandbox{}, err
			}
			id := newSandboxID()
			nowUTC := s.now().Truncate(time.Second)
			nowStr := FormatTimestamp(nowUTC)
			gwPolicyFP := ""
			if daemonv1.NetworkRequiresGateway(network) {
				gwPolicyFP = ComputeGatewayPolicyFingerprint(caller.Gateway)
			}
			return Sandbox{
				ID:                 id,
				CallerID:           callerID,
				CreateKey:          createKey,
				RequestFingerprint: fp,
				CreationID:         creationID,
				RequestDefaults:    defaults,
				TemplateName:       tmpl.Name,
				Network:            network,
				ResourceProfile:    profile,
				TemplateSnapshot: TemplateSnapshot{
					Name:                tmpl.Name,
					Platform:            tmpl.Platform,
					ImageDigest:         tmpl.ImageDigest,
					DaemonImageDigest:   tmpl.DaemonImageDigest,
					UID:                 tmpl.UID,
					GID:                 tmpl.GID,
					DefaultWorkdir:      tmpl.DefaultWorkdir,
					CPUMillis:           StandardCPULimitMillis,
					MemoryMiB:           StandardMemoryLimitMiB,
					EphemeralStorageMiB: StandardEphemeralLimitMiB,
					WorkVolumeMiB:       StandardWorkVolumeMiB,
				},
				TemplateEnv:                cloneStringMap(tmpl.DefaultEnv),
				Labels:                     cloneStringMap(req.Labels),
				QueueTimeoutSeconds:        queueTimeout,
				ProvisioningTimeoutSeconds: provTimeout,
				IdleTimeoutSeconds:         idleTimeout,
				TTLSeconds:                 ttl,
				State:                      StateQueued,
				CreatedAt:                  nowStr,
				QueueDeadlineAt:            FormatTimestamp(nowUTC.Add(time.Duration(queueTimeout) * time.Second)),
				SecretName:                 "sbx-" + id + "-tls",
				SecretOp:                   OpNeverStarted,
				PodName:                    "sbx-" + id,
				PodOp:                      OpNeverStarted,
				GatewayPolicyFingerprint:   gwPolicyFP,
				GatewayAuthOp:              OpNeverStarted,
				GatewayAuthCleaned:         true,
				UpdatedAt:                  nowStr,
			}, nil
		},
	})
	if err != nil {
		return SandboxView{}, false, err
	}
	if created {
		s.nudge()
	}
	return stored.ToView(s.timeLimits.MaxExecTimeoutSeconds), created, nil
}

func optInt(p *int, def int) int {
	if p != nil {
		return *p
	}
	return def
}

// Get returns a caller-scoped Sandbox view directly from SQLite (zero external calls, no lease renewal).
func (s *Service) Get(ctx context.Context, callerID, id string) (SandboxView, error) {
	rec, err := s.store.GetSandbox(ctx, callerID, id)
	if err != nil {
		return SandboxView{}, err
	}
	return rec.ToView(s.timeLimits.MaxExecTimeoutSeconds), nil
}

// GetByCreateKey performs a read-only createKey lookup scoped to callerID (zero side effects).
func (s *Service) GetByCreateKey(ctx context.Context, callerID, createKey string) (CreateKeyView, error) {
	rec, err := s.store.GetSandboxByCreateKey(ctx, callerID, createKey)
	if err != nil {
		return CreateKeyView{}, err
	}
	return CreateKeyView{
		CreateKey:          rec.CreateKey,
		RequestFingerprint: rec.RequestFingerprint,
		Sandbox:            rec.ToView(s.timeLimits.MaxExecTimeoutSeconds),
	}, nil
}

// List returns caller-scoped Sandboxes filtered by optional state with stable cursor pagination.
func (s *Service) List(ctx context.Context, callerID, state string, limit int, cursor string) (SandboxPage, error) {
	if state != "" && !IsValidState(state) {
		return SandboxPage{}, invalidArg("invalid state filter")
	}
	page, err := s.store.ListSandboxes(ctx, ListFilter{
		CallerID: callerID,
		State:    state,
		Limit:    limit,
		Cursor:   cursor,
	})
	if err != nil {
		return SandboxPage{}, err
	}
	items := make([]SandboxView, 0, len(page.Items))
	for _, rec := range page.Items {
		items = append(items, rec.ToView(s.timeLimits.MaxExecTimeoutSeconds))
	}
	return SandboxPage{
		Items:      items,
		NextCursor: strPtrOrNil(page.NextCursor),
	}, nil
}

// Delete records caller cancellation/deletion intent without holding external locks.
func (s *Service) Delete(ctx context.Context, callerID, id string) (SandboxView, int, error) {
	rec, status, err := s.store.RequestDeleteSandbox(ctx, callerID, id, s.now())
	if err != nil {
		return SandboxView{}, 0, err
	}
	if status == http.StatusAccepted {
		s.nudge()
	}
	return rec.ToView(s.timeLimits.MaxExecTimeoutSeconds), status, nil
}

// Run executes the bounded periodic reconciliation and dequeue loop until ctx is canceled,
// then drains all in-flight per-ID workers before returning so SQLite can be closed safely.
func (s *Service) Run(ctx context.Context) {
	s.Step(ctx)
	ticker := time.NewTicker(s.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.wg.Wait()
			return
		case <-ticker.C:
			s.Step(ctx)
		case <-s.nudgeCh:
			s.Step(ctx)
		}
	}
}

// WaitIdle blocks until all currently spawned per-ID worker goroutines have completed.
func (s *Service) WaitIdle() { s.wg.Wait() }

// Step performs one non-blocking scheduling pass: sweeps expired retention rows,
// expires/dequeues queued sandboxes, and dispatches eligible active/terminating
// rows across isolated provision and cleanup pools in least-recently-checked order.
func (s *Service) Step(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	now := s.now()

	if _, err := s.store.PurgeExpiredSandboxes(ctx, now); err != nil && ctx.Err() == nil {
		s.logger.Error("sandbox retention purge failed", "err", err)
	}

	callerPolicy := func(callerID, network string) DequeueDecision {
		c, err := s.authorizeNetwork(callerID, network)
		if err != nil {
			return DequeueDecision{Authorized: false, MaxActive: 0}
		}
		fp := ""
		if daemonv1.NetworkRequiresGateway(network) {
			fp = ComputeGatewayPolicyFingerprint(c.Gateway)
		}
		return DequeueDecision{
			Authorized:               true,
			MaxActive:                c.MaxActive,
			GatewayPolicyFingerprint: fp,
		}
	}
	for {
		if ctx.Err() != nil {
			return
		}
		claimed, err := s.store.ClaimNextQueuedSandbox(ctx, s.now(), s.globalMaxActive, callerPolicy)
		if err != nil {
			if ctx.Err() == nil {
				s.logger.Error("sandbox dequeue failed", "err", err)
			}
			break
		}
		if !claimed {
			break
		}
	}

	refs, err := s.store.ListActiveSandboxes(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Error("list active sandboxes failed", "err", err)
		}
		return
	}

	// Fair in-memory round-robin order (least-recently-checked first) without
	// writing Touch timestamps to SQLite on every steady-state tick.
	activeSet := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		activeSet[ref.ID] = struct{}{}
	}
	s.mu.Lock()
	for id := range s.lastChecked {
		if _, alive := activeSet[id]; !alive {
			delete(s.lastChecked, id)
		}
	}
	sort.SliceStable(refs, func(i, j int) bool {
		return s.lastChecked[refs[i].ID].Before(s.lastChecked[refs[j].ID])
	})
	s.mu.Unlock()

	for _, ref := range refs {
		if ctx.Err() != nil {
			return
		}
		var interval time.Duration
		if ref.UnresolvedSince != "" {
			interval = s.unresolvedPollInterval
		} else if ref.State == StateReady && !ref.HasPendingUpload && !ref.HasPendingExec {
			interval = readyPollInterval
		}
		if interval > 0 {
			s.mu.Lock()
			last := s.lastChecked[ref.ID]
			s.mu.Unlock()
			if !last.IsZero() && now.Sub(last) < interval {
				continue
			}
		}
		if ref.State == StateTerminating {
			s.tryDispatch(ctx, ref.ID, s.cleanupSem, s.reconcileTerminating)
		} else {
			s.tryDispatch(ctx, ref.ID, s.provisionSem, s.reconcileActive)
		}
	}
}

func (s *Service) tryDispatch(ctx context.Context, id string, sem chan struct{}, fn func(context.Context, string) bool) {
	if ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	if _, busy := s.inFlight[id]; busy {
		s.mu.Unlock()
		return
	}
	select {
	case sem <- struct{}{}:
		s.inFlight[id] = struct{}{}
		s.lastChecked[id] = s.now()
		s.wg.Add(1)
	default:
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		shouldNudge := false
		defer func() {
			s.mu.Lock()
			delete(s.inFlight, id)
			s.lastChecked[id] = s.now()
			s.mu.Unlock()
			<-sem
			if shouldNudge && ctx.Err() == nil {
				s.nudge()
			}
		}()
		shouldNudge = fn(ctx, id)
	}()
}

// ---- Unified identity & absence arbitration ----

type objectPresence int

const (
	// presenceAbsent: authoritative 404 when an original UID is already recorded (proves original gone).
	presenceAbsent objectPresence = iota
	// presenceUnknownAbsent: 404 when no UID is recorded (NEVER proves late create impossible).
	presenceUnknownAbsent
	// presenceReplaced: object exists with a non-empty DIFFERENT UID than recorded (proves original gone; never touch substitute).
	presenceReplaced
	// presenceOwnedMatch: object exists with matching ownership labels, creationID, and (if recorded) exact UID.
	presenceOwnedMatch
	// presenceTamperedSameUID: object with the SAME recorded UID still exists, but labels or creationID were altered/dropped (NEVER delete, NEVER treat as gone).
	presenceTamperedSameUID
	// presenceForeignUnknown: object exists while our UID is unknown, and lacks our ownership labels or creationID (NEVER claim, NEVER delete).
	presenceForeignUnknown
	// presenceInvalidObservation: object exists with empty UID (defensive fail-closed).
	presenceInvalidObservation
)

type objectObservation struct {
	Exists     bool
	Deleting   bool
	UID        string
	Owned      bool
	CreationID string
}

func classifyObjectPresence(obs objectObservation, expectedUID, expectedCreationID string) objectPresence {
	if !obs.Exists {
		if expectedUID != "" {
			return presenceAbsent
		}
		return presenceUnknownAbsent
	}
	if obs.UID == "" {
		return presenceInvalidObservation
	}
	if expectedUID != "" {
		if obs.UID != expectedUID {
			return presenceReplaced
		}
		if obs.Owned && obs.CreationID == expectedCreationID {
			return presenceOwnedMatch
		}
		return presenceTamperedSameUID
	}
	if obs.Owned && obs.CreationID == expectedCreationID {
		return presenceOwnedMatch
	}
	return presenceForeignUnknown
}

// resourceHandle abstracts the shared Secret/Pod identity, outcome recording,
// observation, and UID-preconditioned cleanup operations without creating a second controller.
type resourceHandle struct {
	kind       string // "Secret" or "Pod"
	op         string
	uid        string
	cleaned    bool
	creationID string
	get        func(context.Context) (objectObservation, error)
	del        func(context.Context, string) DeleteResult
	recordOp   func(context.Context, string, string, bool) error
	markClean  func(context.Context) error
}

func (s *Service) secretHandle(rec Sandbox, forCleanup bool) resourceHandle {
	getFn := s.runtime.GetSecret
	if forCleanup {
		getFn = s.runtime.GetSecretForCleanup
	}
	return resourceHandle{
		kind:       "Secret",
		op:         rec.SecretOp,
		uid:        rec.SecretUID,
		cleaned:    rec.SecretCleaned,
		creationID: rec.CreationID,
		get: func(ctx context.Context) (objectObservation, error) {
			obs, err := getFn(ctx, rec.ID)
			return objectObservation{Exists: obs.Exists, UID: obs.UID, Owned: obs.Owned, CreationID: obs.CreationID}, err
		},
		del: func(ctx context.Context, uid string) DeleteResult {
			return s.runtime.DeleteSecret(ctx, rec.ID, uid)
		},
		recordOp: func(ctx context.Context, op, uid string, cleaned bool) error {
			return s.store.RecordSecretOutcome(ctx, rec.ID, op, uid, cleaned, s.now())
		},
		markClean: func(ctx context.Context) error {
			return s.store.MarkSandboxSecretCleaned(ctx, rec.ID, s.now())
		},
	}
}

func (s *Service) podHandle(rec Sandbox, forCleanup bool) resourceHandle {
	getFn := s.runtime.GetPod
	if forCleanup {
		getFn = s.runtime.GetPodForCleanup
	}
	return resourceHandle{
		kind:       "Pod",
		op:         rec.PodOp,
		uid:        rec.PodUID,
		cleaned:    rec.PodCleaned,
		creationID: rec.CreationID,
		get: func(ctx context.Context) (objectObservation, error) {
			obs, err := getFn(ctx, rec.ID)
			return objectObservation{Exists: obs.Exists, Deleting: obs.Deleting, UID: obs.UID, Owned: obs.Owned, CreationID: obs.CreationID}, err
		},
		del: func(ctx context.Context, uid string) DeleteResult {
			return s.runtime.DeletePod(ctx, rec.ID, uid)
		},
		recordOp: func(ctx context.Context, op, uid string, cleaned bool) error {
			return s.store.RecordPodOutcome(ctx, rec.ID, op, uid, cleaned, s.now())
		},
		markClean: func(ctx context.Context) error {
			return s.store.MarkSandboxPodCleaned(ctx, rec.ID, s.now())
		},
	}
}

// ---- Active (provisioning & ready) reconciliation ----

func (s *Service) reconcileActive(ctx context.Context, id string) bool {
	rec, err := s.store.GetSandboxInternal(ctx, id)
	if err != nil {
		return false
	}
	switch rec.State {
	case StateProvisioning:
		return s.reconcileProvisioning(ctx, rec)
	case StateReady:
		return s.reconcileReady(ctx, rec)
	case StateTerminating:
		return true
	default:
		return false
	}
}

func (s *Service) reconcileProvisioning(ctx context.Context, rec Sandbox) bool {
	deadlineAt, err := parseTimestamp(rec.DeadlineAt)
	if err != nil {
		return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
	}
	provDeadlineAt, err := parseTimestamp(rec.ProvisioningDeadlineAt)
	if err != nil {
		provDeadlineAt = deadlineAt
	}

	// If Pod creation has already been attempted (succeeded or unknown), inspect
	// kubelet facts FIRST before applying wall-clock deadline so earlier OOMKilled
	// or abnormal exits are never overwritten after a CP restart.
	if rec.PodOp == OpSucceeded || rec.PodOp == OpUnknown {
		return s.reconcileProvisioningPod(ctx, rec, deadlineAt, provDeadlineAt)
	}
	if rec.PodOp == OpRejected {
		return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, true)
	}

	// Pod has never been started: check deadlines and current authorization before
	// gateway registration, Secret, or Pod creation.
	now := s.now()
	if !now.Before(deadlineAt) {
		return s.failProvisioning(ctx, rec.ID, ReasonDeadlineExceeded, false)
	}
	if !now.Before(provDeadlineAt) {
		return s.failProvisioning(ctx, rec.ID, ReasonProvisioningTimeout, false)
	}
	gwPolicy, authErr := s.authorizeExistingNetwork(&rec)
	if authErr != nil {
		return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
	}

	// Step 0 (gateway-enabled modes): CAS in-flight registration intent, single-shot PUT, and
	// confirm registration BEFORE creating Secret or Pod. Plaintext token lives ONLY
	// in memory during this provisioning pass and is never persisted to SQLite.
	var plaintextGatewayToken string
	if gwPolicy != nil {
		var proceed, nudge bool
		plaintextGatewayToken, proceed, nudge = s.ensureGatewayAuthForProvisioning(ctx, &rec, deadlineAt, gwPolicy)
		if !proceed {
			return nudge
		}
		now = s.now()
		if !now.Before(deadlineAt) {
			return s.failProvisioning(ctx, rec.ID, ReasonDeadlineExceeded, false)
		}
		if !now.Before(provDeadlineAt) {
			return s.failProvisioning(ctx, rec.ID, ReasonProvisioningTimeout, false)
		}
	}

	// Step 1: Ensure Secret exists and is verified ours before creating Pod.
	secHandle := s.secretHandle(rec, false)
	switch rec.SecretOp {
	case OpNeverStarted:
		if daemonv1.NetworkRequiresGateway(rec.Network) && plaintextGatewayToken == "" {
			// Crash between gateway registration confirmation and Secret creation:
			// plaintext token cannot be recovered and must NEVER be re-signed.
			return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
		}
		started, err := s.store.BeginSecretCreate(ctx, rec.ID, s.now())
		if err != nil || !started {
			return false
		}
		res := s.runtime.CreateSecret(ctx, rec.ID, rec.CreationID, deadlineAt, plaintextGatewayToken)
		proceed, nudge := s.handleProvisionCreateResult(ctx, rec, secHandle, res, false)
		if !proceed {
			return nudge
		}
		rec, err = s.store.GetSandboxInternal(ctx, rec.ID)
		if err != nil || rec.State != StateProvisioning {
			return true
		}
	case OpUnknown:
		if !s.resolveUnknownProvision(ctx, rec, secHandle) {
			return false
		}
		rec, err = s.store.GetSandboxInternal(ctx, rec.ID)
		if err != nil || rec.State != StateProvisioning {
			return true
		}
		if daemonv1.NetworkRequiresGateway(rec.Network) {
			proceed, nudge := s.verifySecretBeforePod(ctx, rec)
			if !proceed {
				return nudge
			}
		}
	case OpRejected:
		return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
	case OpSucceeded:
		// Crash-recovery guard: Secret succeeded earlier while Pod never started.
		// Verify original Secret UID, ownership labels, creationID, and (for gateway modes)
		// token digest are still intact before mounting it into a new Pod.
		proceed, nudge := s.verifySecretBeforePod(ctx, rec)
		if !proceed {
			return nudge
		}
	}

	// Re-check deadlines right before initiating Pod creation.
	now = s.now()
	if !now.Before(deadlineAt) {
		return s.failProvisioning(ctx, rec.ID, ReasonDeadlineExceeded, false)
	}
	if !now.Before(provDeadlineAt) {
		return s.failProvisioning(ctx, rec.ID, ReasonProvisioningTimeout, false)
	}

	// Step 2: Create Pod.
	var gwClusterIP string
	if daemonv1.NetworkRequiresGateway(rec.Network) {
		if s.gatewayClusterIP == "" {
			return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
		}
		gwClusterIP = s.gatewayClusterIP
	}
	started, err := s.store.BeginPodCreate(ctx, rec.ID, s.now())
	if err != nil || !started {
		return false
	}
	res := s.runtime.CreatePod(ctx, PodSpec{
		SandboxID:                  rec.ID,
		CreationID:                 rec.CreationID,
		Network:                    rec.Network,
		GatewayClusterIP:           gwClusterIP,
		TemplateImage:              rec.TemplateSnapshot.ImageDigest,
		DaemonImage:                rec.TemplateSnapshot.DaemonImageDigest,
		UID:                        rec.TemplateSnapshot.UID,
		GID:                        rec.TemplateSnapshot.GID,
		DeadlineAt:                 deadlineAt,
		IdleTimeoutSeconds:         rec.IdleTimeoutSeconds,
		CPURequestMillis:           StandardCPURequestMillis,
		CPULimitMillis:             rec.TemplateSnapshot.CPUMillis,
		MemoryRequestMiB:           StandardMemoryRequestMiB,
		MemoryLimitMiB:             rec.TemplateSnapshot.MemoryMiB,
		EphemeralStorageRequestMiB: StandardEphemeralRequestMiB,
		EphemeralStorageLimitMiB:   rec.TemplateSnapshot.EphemeralStorageMiB,
		WorkVolumeMiB:              rec.TemplateSnapshot.WorkVolumeMiB,
		DaemonStateMiB:             StandardDaemonStateMiB,
		TemplateEnv:                rec.TemplateEnv,
	})
	podHandle := s.podHandle(rec, false)
	proceed, nudge := s.handleProvisionCreateResult(ctx, rec, podHandle, res, true)
	if !proceed {
		return nudge
	}
	rec, err = s.store.GetSandboxInternal(ctx, rec.ID)
	if err != nil || rec.State != StateProvisioning {
		return true
	}
	return s.reconcileProvisioningPod(ctx, rec, deadlineAt, provDeadlineAt)
}

func (s *Service) ensureGatewayAuthForProvisioning(ctx context.Context, rec *Sandbox, deadlineAt time.Time, gwPolicy *CallerGatewayPolicy) (plaintextToken string, proceed, nudge bool) {
	switch rec.GatewayAuthOp {
	case OpSucceeded:
		return "", true, false
	case OpUnknown, OpRejected:
		return "", false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
	case OpNeverStarted:
		gwCtx, cancel := context.WithTimeout(ctx, s.gatewayCallTimeout)
		instanceID, instErr := s.gateway.ExecutionInstance(gwCtx)
		cancel()
		if instErr != nil || instanceID == "" {
			return "", false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
		}

		tok, tokSHA, err := newGatewayToken()
		if err != nil {
			return "", false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
		}

		// CAS persist intent (op=unknown, cleaned=0, instanceID, tokenSHA256) BEFORE PUT.
		started, err := s.store.BeginGatewayAuthRegister(ctx, rec.ID, instanceID, tokSHA, s.now())
		if err != nil || !started {
			return "", false, false
		}

		putCtx, putCancel := context.WithTimeout(ctx, s.gatewayCallTimeout)
		res := s.gateway.RegisterSandboxAuthorization(putCtx, sandboxGatewayAuthID(rec.ID), GatewayAuthorization{
			TokenSHA256:   tokSHA,
			Protocols:     []string{GatewayProtocolResponses},
			Models:        append([]string(nil), gwPolicy.Models...),
			MaxRequests:   gwPolicy.MaxRequests,
			MaxConcurrent: gwPolicy.MaxConcurrent,
			ExpiresAt:     deadlineAt,
		})
		putCancel()

		persistCtx, persistCancel := context.WithTimeout(context.Background(), detachedPersistTimeout)
		defer persistCancel()

		switch res.Outcome {
		case OpSucceeded:
			if res.InstanceID == "" {
				return "", false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
			}
			// Retain late in-flight confirmation even if caller concurrently deleted (state=terminating).
			if err := s.store.RecordGatewayAuthOutcome(persistCtx, rec.ID, OpSucceeded, res.InstanceID, false, s.now()); err != nil {
				s.logger.Error("record sandbox gateway auth confirmation failed", "sandbox_id", rec.ID)
				return "", false, false
			}
			if res.InstanceID != instanceID {
				return "", false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
			}
			refreshed, err := s.store.GetSandboxInternal(persistCtx, rec.ID)
			if err != nil || refreshed.State != StateProvisioning {
				return "", false, true
			}
			*rec = refreshed
			return tok, true, false
		case OpRejected:
			if err := s.store.RecordGatewayAuthOutcome(persistCtx, rec.ID, OpRejected, "", true, s.now()); err != nil {
				s.logger.Error("record sandbox gateway auth rejection failed", "sandbox_id", rec.ID)
				return "", false, false
			}
			return "", false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
		default:
			return "", false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
		}
	default:
		return "", false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
	}
}

func (s *Service) verifySecretBeforePod(ctx context.Context, rec Sandbox) (proceed, nudge bool) {
	obs, err := s.runtime.GetSecret(ctx, rec.ID)
	if err != nil {
		return false, false
	}
	presence := classifyObjectPresence(
		objectObservation{Exists: obs.Exists, UID: obs.UID, Owned: obs.Owned, CreationID: obs.CreationID},
		rec.SecretUID, rec.CreationID,
	)
	switch presence {
	case presenceOwnedMatch:
		if daemonv1.NetworkRequiresGateway(rec.Network) {
			if _, tokErr := s.runtime.ReadSecretGatewayToken(ctx, rec.ID, rec.SecretUID, rec.CreationID, rec.GatewayTokenSHA256); tokErr != nil {
				if errors.Is(tokErr, ErrRuntimeSecretInvalid) {
					return false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, true)
				}
				return false, false
			}
		}
		return true, false
	case presenceAbsent, presenceReplaced:
		// Original Secret is proven gone; mark secret cleaned only if persisted cleanly.
		if err := s.store.MarkSandboxSecretCleaned(ctx, rec.ID, s.now()); err != nil {
			s.logger.Error("mark sandbox secret cleaned failed", "sandbox_id", rec.ID)
			return false, false
		}
		return false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, true)
	case presenceTamperedSameUID:
		// Same Secret UID still exists but labels/creationID were altered; never mount or delete it.
		if s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, true) {
			s.flagUnresolved(ctx, rec, "Secret with recorded UID lost ownership labels or creation-id; manual verification required")
			return false, true
		}
		return false, false
	default:
		return false, false
	}
}

func (s *Service) handleProvisionCreateResult(ctx context.Context, rec Sandbox, h resourceHandle, res CreateResult, isPod bool) (proceed, nudge bool) {
	switch res.Outcome {
	case OpSucceeded:
		if err := h.recordOp(ctx, OpSucceeded, res.UID, false); err != nil {
			// Do not proceed assuming UID was persisted; next cycle recovers via persisted unknown.
			s.logger.Error("record sandbox resource create success failed", "sandbox_id", rec.ID, "resource", h.kind)
			return false, false
		}
		return true, false
	case OpNeverStarted, OpRejected:
		if err := h.recordOp(ctx, OpRejected, "", true); err != nil {
			// Failed to persist rejected outcome: stay unknown and re-verify on next cycle.
			s.logger.Error("record sandbox resource create rejection failed", "sandbox_id", rec.ID, "resource", h.kind)
			return false, false
		}
		return false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, isPod)
	case OpAlreadyExists:
		obs, err := h.get(ctx)
		if err != nil {
			return false, false
		}
		switch classifyObjectPresence(obs, "", h.creationID) {
		case presenceOwnedMatch:
			if err := h.recordOp(ctx, OpSucceeded, obs.UID, false); err != nil {
				s.logger.Error("record sandbox resource claim failed", "sandbox_id", rec.ID, "resource", h.kind)
				return false, false
			}
			return true, false
		case presenceForeignUnknown:
			// Foreign object caused 409 AlreadyExists; our Create did not create it. Never touch it.
			if err := h.recordOp(ctx, OpRejected, "", true); err != nil {
				s.logger.Error("record sandbox foreign AlreadyExists rejection failed", "sandbox_id", rec.ID, "resource", h.kind)
				return false, false
			}
			return false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, isPod)
		default:
			// Ambiguous 409 followed by 404 or empty UID: stay unknown and stop provisioning without rebuilding.
			return false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
		}
	default:
		// OutcomeUnknown: inspect once, never rebuild or treat 404 as absent.
		return s.resolveUnknownProvision(ctx, rec, h), false
	}
}

func (s *Service) resolveUnknownProvision(ctx context.Context, rec Sandbox, h resourceHandle) bool {
	obs, err := h.get(ctx)
	if err != nil {
		return false
	}
	switch classifyObjectPresence(obs, "", h.creationID) {
	case presenceOwnedMatch:
		if err := h.recordOp(ctx, OpSucceeded, obs.UID, false); err != nil {
			s.logger.Error("record sandbox unknown recovery claim failed", "sandbox_id", rec.ID, "resource", h.kind)
			return false
		}
		return true
	case presenceForeignUnknown:
		if s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false) {
			s.flagUnresolved(ctx, rec, "foreign "+h.kind+" occupies expected sandbox name; manual verification required")
		}
		return false
	default:
		// 404 while op=unknown: NEVER rebuild and NEVER conclude absent.
		return false
	}
}

func (s *Service) reconcileProvisioningPod(ctx context.Context, rec Sandbox, deadlineAt, provDeadlineAt time.Time) bool {
	obs, err := s.runtime.GetPod(ctx, rec.ID)
	if err != nil {
		// Transient K8s error != Pod absent. Once past deadlineAt or provDeadlineAt,
		// fence immediately into terminating with NULL terminationReason so cleanup
		// determines the true attribution from kubelet facts before deleting the Pod.
		now := s.now()
		if !now.Before(deadlineAt) || !now.Before(provDeadlineAt) {
			return s.failProvisioning(ctx, rec.ID, "", false)
		}
		return false
	}

	if rec.PodOp == OpUnknown {
		presence := classifyObjectPresence(
			objectObservation{Exists: obs.Exists, UID: obs.UID, Owned: obs.Owned, CreationID: obs.CreationID},
			"", rec.CreationID,
		)
		switch presence {
		case presenceOwnedMatch:
			if err := s.store.RecordPodOutcome(ctx, rec.ID, OpSucceeded, obs.UID, false, s.now()); err != nil {
				s.logger.Error("record sandbox pod recovery claim failed", "sandbox_id", rec.ID)
				return false
			}
			rec.PodOp = OpSucceeded
			rec.PodUID = obs.UID
		case presenceForeignUnknown:
			if s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false) {
				s.flagUnresolved(ctx, rec, "foreign Pod occupies expected sandbox name; manual verification required")
			}
			return true
		default:
			// Unknown Pod still 404: apply provisioning/absolute deadline and
			// lost-authorization guard without marking pod_cleaned.
			now := s.now()
			if !now.Before(deadlineAt) {
				return s.failProvisioning(ctx, rec.ID, ReasonDeadlineExceeded, false)
			}
			if !now.Before(provDeadlineAt) {
				return s.failProvisioning(ctx, rec.ID, ReasonProvisioningTimeout, false)
			}
			if _, err := s.authorizeExistingNetwork(&rec); err != nil {
				return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
			}
			return false
		}
	}

	presence := classifyObjectPresence(
		objectObservation{Exists: obs.Exists, UID: obs.UID, Owned: obs.Owned, CreationID: obs.CreationID},
		rec.PodUID, rec.CreationID,
	)
	switch presence {
	case presenceAbsent, presenceReplaced:
		return s.failProvisioning(ctx, rec.ID, ReasonPodLost, true)
	case presenceTamperedSameUID:
		if s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false) {
			s.flagUnresolved(ctx, rec, "Pod with recorded UID lost ownership labels or creation-id; manual verification required")
		}
		return true
	case presenceInvalidObservation:
		return false
	}

	// Owned matching Pod: check kubelet termination facts FIRST (before wall-clock deadlines).
	if obs.ContainerTerminated || obs.Phase == PodPhaseFailed || obs.Phase == PodPhaseSucceeded {
		reason := classifyKubeletTermination(obs, deadlineAt, ReasonProvisioningFailed)
		return s.failProvisioning(ctx, rec.ID, reason, false)
	}
	if obs.Deleting {
		return s.failProvisioning(ctx, rec.ID, ReasonPodLost, false)
	}

	// Pod has not exited yet: check wall-clock deadlines and current authorization
	// AFTER preserving original Pod UID and kubelet termination facts above.
	now := s.now()
	if !now.Before(deadlineAt) {
		return s.failProvisioning(ctx, rec.ID, ReasonDeadlineExceeded, false)
	}
	if !now.Before(provDeadlineAt) {
		return s.failProvisioning(ctx, rec.ID, ReasonProvisioningTimeout, false)
	}
	if _, err := s.authorizeExistingNetwork(&rec); err != nil {
		return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
	}
	if obs.Phase != PodPhaseRunning || obs.IP == "" {
		return false
	}

	ready, err := s.runtime.VerifyReady(ctx, ReadyExpectation{
		SandboxID:          rec.ID,
		PodUID:             rec.PodUID,
		Network:            rec.Network,
		DeadlineAt:         deadlineAt,
		IdleTimeoutSeconds: rec.IdleTimeoutSeconds,
	})
	if err != nil {
		if errors.Is(err, ErrRuntimeDaemonUnreachable) || errors.Is(err, ErrRuntimePodNotRunning) {
			return false
		}
		var apiErr *DaemonAPIError
		if errors.As(err, &apiErr) {
			switch apiErr.Body.Code {
			case daemonv1.ErrCodeDeadlineExpired:
				return s.failProvisioning(ctx, rec.ID, ReasonDeadlineExceeded, false)
			case daemonv1.ErrCodeDaemonUnhealthy:
				return s.failProvisioning(ctx, rec.ID, ReasonDaemonUnhealthy, false)
			default:
				return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
			}
		}
		if errors.Is(err, ErrRuntimeTLSIdentity) ||
			errors.Is(err, ErrRuntimeIdentityInvalid) ||
			errors.Is(err, ErrRuntimePodUIDMismatch) ||
			errors.Is(err, ErrRuntimeOwnershipMismatch) {
			return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
		}
		return false
	}

	// A gateway restart during provisioning invalidates the registration.
	if daemonv1.NetworkRequiresGateway(rec.Network) {
		if rec.GatewayAuthOp != OpSucceeded || rec.GatewayInstanceID == "" {
			return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
		}
		gwCtx, gwCancel := context.WithTimeout(ctx, s.gatewayCallTimeout)
		curInst, instErr := s.gateway.ExecutionInstance(gwCtx)
		gwCancel()
		if instErr != nil || curInst != rec.GatewayInstanceID {
			return s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
		}
	}

	publishNow := s.now()
	if !publishNow.Before(deadlineAt) {
		return s.failProvisioning(ctx, rec.ID, ReasonDeadlineExceeded, false)
	}
	if !publishNow.Before(provDeadlineAt) {
		return s.failProvisioning(ctx, rec.ID, ReasonProvisioningTimeout, false)
	}
	daemonLimit := int(ready.ExecMaxTimeoutSeconds)
	if daemonLimit == 0 {
		daemonLimit = daemonv1.LegacyExecMaxTimeoutSeconds
	}
	applied, err := s.store.MarkSandboxReady(ctx, rec.ID, rec.PodUID, daemonLimit, publishNow)
	if err != nil {
		s.logger.Error("mark sandbox ready failed", "sandbox_id", rec.ID)
		return false
	}
	return !applied
}

func (s *Service) failProvisioning(ctx context.Context, id, reason string, podCleaned bool) bool {
	applied, err := s.store.TransitionSandboxTerminating(ctx, id, StateProvisioning, reason, podCleaned, s.now())
	if err != nil {
		s.logger.Error("transition provisioning sandbox terminating failed", "sandbox_id", id)
		return false
	}
	return applied
}

func (s *Service) reconcileReady(ctx context.Context, rec Sandbox) bool {
	deadlineAt, err := parseTimestamp(rec.DeadlineAt)
	if err != nil {
		return false
	}
	// 1. ALWAYS read K8s/kubelet facts FIRST so recovery wall-clock never overwrites
	// earlier OOMKilled / exit 124 / pod_lost termination.
	obs, err := s.runtime.GetPod(ctx, rec.ID)
	if err != nil {
		// K8s error != Pod absent. Past absolute deadlineAt, fence immediately into
		// terminating with NULL terminationReason so cleanup inspects the original Pod
		// and preserves any earlier OOM/exit attribution before deleting it.
		if !s.now().Before(deadlineAt) {
			return s.transitionReadyTerminating(ctx, rec.ID, "", false)
		}
		uNudge := s.checkPendingUploadDeadlineOnK8sError(ctx, rec, deadlineAt)
		eNudge := s.checkPendingExecDeadlineOnK8sError(ctx, rec, deadlineAt)
		return uNudge || eNudge
	}
	presence := classifyObjectPresence(
		objectObservation{Exists: obs.Exists, UID: obs.UID, Owned: obs.Owned, CreationID: obs.CreationID},
		rec.PodUID, rec.CreationID,
	)
	switch presence {
	case presenceAbsent, presenceReplaced:
		applied := s.transitionReadyTerminating(ctx, rec.ID, ReasonPodLost, true)
		if err := s.store.MarkSandboxStartingUploadsUnknown(ctx, rec.ID, s.now()); err != nil {
			s.logger.Error("mark starting uploads unknown on pod loss failed", "sandbox_id", rec.ID, "err", err)
		}
		if err := s.store.MarkSandboxExecsLostOnPodLoss(ctx, rec.ID, true, s.now()); err != nil {
			s.logger.Error("mark non-terminal execs lost on pod loss failed", "sandbox_id", rec.ID, "err", err)
		}
		return applied
	case presenceTamperedSameUID:
		if s.transitionReadyTerminating(ctx, rec.ID, ReasonPodLost, false) {
			s.flagUnresolved(ctx, rec, "Pod with recorded UID lost ownership labels or creation-id; manual verification required")
			return true
		}
		return false
	case presenceInvalidObservation:
		return false
	}

	if obs.ContainerTerminated || obs.Phase == PodPhaseFailed || obs.Phase == PodPhaseSucceeded {
		applied := s.transitionReadyTerminating(ctx, rec.ID, classifyKubeletTermination(obs, deadlineAt, ReasonPodLost), false)
		if err := s.store.MarkSandboxStartingUploadsUnknown(ctx, rec.ID, s.now()); err != nil {
			s.logger.Error("mark starting uploads unknown on container exit failed", "sandbox_id", rec.ID, "err", err)
		}
		if err := s.store.MarkSandboxExecsLostOnPodLoss(ctx, rec.ID, true, s.now()); err != nil {
			s.logger.Error("mark non-terminal execs lost on container exit failed", "sandbox_id", rec.ID, "err", err)
		}
		return applied
	}
	if obs.Deleting {
		return s.transitionReadyTerminating(ctx, rec.ID, ReasonPodLost, false)
	}

	// 2. Pod is still live: check absolute deadline (does not require daemon agreement).
	if !s.now().Before(deadlineAt) {
		return s.transitionReadyTerminating(ctx, rec.ID, ReasonDeadlineExceeded, false)
	}

	// 2b. Reconcile any pending (starting/unknown) upload or unconfirmed exec before idle
	// checks so recovery/convergence is never delayed by idle polling or ready intervals.
	if handled, shouldNudge := s.reconcilePendingUploadOnReady(ctx, rec, deadlineAt); handled {
		return shouldNudge
	}
	if handled, shouldNudge := s.reconcilePendingExecOnReady(ctx, rec, deadlineAt); handled {
		return shouldNudge
	}

	// 3. Query daemon status over A2 mTLS (re-verifying Pod UID and IP).
	status, err := s.runtime.GetDaemonStatus(ctx, rec.ID, rec.PodUID)
	if err != nil {
		var apiErr *DaemonAPIError
		if errors.As(err, &apiErr) && apiErr.Body.Code == daemonv1.ErrCodeDaemonUnhealthy {
			return s.transitionReadyTerminating(ctx, rec.ID, ReasonDaemonUnhealthy, false)
		}
		return false
	}

	// 3b. Sync ALL confirmed non-terminal execs via one batch snapshot before evaluating
	// idle fence or unhealthy transitions; on DB error wait for retry instead of advancing.
	if !s.syncConfirmedActiveExecsOnReady(ctx, rec, status.ActiveOp) {
		return false
	}

	switch status.Lifecycle {
	case daemonv1.LifecycleUnhealthy:
		return s.transitionReadyTerminating(ctx, rec.ID, ReasonDaemonUnhealthy, false)
	case daemonv1.LifecycleDeadlineExpired:
		return s.transitionReadyTerminating(ctx, rec.ID, ReasonDeadlineExceeded, false)
	case daemonv1.LifecycleIdleFenced:
		reason := ReasonIdleTimeout
		if status.FenceReason != nil {
			switch *status.FenceReason {
			case daemonv1.FenceReasonDeadlineExceeded:
				reason = ReasonDeadlineExceeded
			case daemonv1.FenceReasonDaemonUnhealthy:
				reason = ReasonDaemonUnhealthy
			}
		}
		return s.transitionReadyTerminating(ctx, rec.ID, reason, false)
	case daemonv1.LifecycleRunning:
		if status.ActiveOp != nil {
			return false
		}
		idleSince, err1 := parseTimestamp(status.IdleSince)
		serverTime, err2 := parseTimestamp(status.ServerTime)
		if err1 != nil || err2 != nil || serverTime.Sub(idleSince) < time.Duration(rec.IdleTimeoutSeconds)*time.Second {
			return false
		}
		fenceResp, err := s.runtime.IdleFence(ctx, rec.ID, rec.PodUID)
		if err != nil || !fenceResp.Fenced {
			return false
		}
		switch fenceResp.Reason {
		case daemonv1.FenceReasonIdleTimeout:
			return s.transitionReadyTerminating(ctx, rec.ID, ReasonIdleTimeout, false)
		case daemonv1.FenceReasonDeadlineExceeded:
			return s.transitionReadyTerminating(ctx, rec.ID, ReasonDeadlineExceeded, false)
		case daemonv1.FenceReasonDaemonUnhealthy:
			return s.transitionReadyTerminating(ctx, rec.ID, ReasonDaemonUnhealthy, false)
		}
	}
	return false
}

func (s *Service) transitionReadyTerminating(ctx context.Context, id, reason string, podCleaned bool) bool {
	applied, err := s.store.TransitionSandboxTerminating(ctx, id, StateReady, reason, podCleaned, s.now())
	if err != nil {
		s.logger.Error("transition ready sandbox terminating failed", "sandbox_id", id)
		return false
	}
	return applied
}

// ---- Unified cleanup reconciliation (physical Pod->Secret + gateway auth -> Finalize once) ----

func (s *Service) reconcileTerminating(ctx context.Context, id string) bool {
	rec, err := s.store.GetSandboxInternal(ctx, id)
	if err != nil || rec.State != StateTerminating {
		return false
	}

	// Physical cleanup runs first so a slow/unreachable gateway never blocks Pod or Secret deletion;
	// gateway auth cleanup always gets a bounded chance in the same pass even if physical steps pause early.
	physicalDone := s.reconcileTerminatingPhysical(ctx, &rec)
	gwDone := s.reconcileGatewayAuthCleanup(ctx, &rec, physicalDone)
	if !physicalDone || !gwDone {
		return false
	}

	if rec.TerminationReason == "" {
		reason := s.fallbackTerminationReason(rec)
		if err := s.store.SetSandboxTerminationReasonIfUnset(ctx, rec.ID, reason, s.now()); err != nil {
			s.logger.Error("set fallback sandbox termination reason failed", "sandbox_id", rec.ID)
			return false
		}
		rec.TerminationReason = reason
	}
	applied, err := s.store.FinalizeSandboxTerminated(ctx, rec.ID, s.now())
	if err != nil {
		s.logger.Error("finalize sandbox terminated failed", "sandbox_id", rec.ID)
		return false
	}
	return applied
}

func (s *Service) reconcileTerminatingPhysical(ctx context.Context, rec *Sandbox) bool {
	if !rec.PodCleaned && rec.TerminationReason == "" {
		if !s.attributeTerminatingPod(ctx, rec) {
			return false
		}
		rec.resetCleanupWindow(s.now())
	}

	if !rec.PodCleaned {
		s.probeUploadBeforeDelete(ctx, *rec)
		if !s.probeExecsBeforeDelete(ctx, *rec) {
			if s.pastUnresolvedWindow(*rec) {
				s.flagUnresolved(ctx, *rec, "unable to persist observed exec results before Pod deletion; manual verification required")
			}
			return false
		}
		if !s.cleanupResource(ctx, *rec, s.podHandle(*rec, true), s.tryGracefulStopPod) {
			return false
		}
		rec.PodCleaned = true
		if err := s.store.MarkSandboxStartingUploadsUnknown(ctx, rec.ID, s.now()); err != nil {
			s.logger.Error("mark starting uploads unknown after pod cleanup failed", "sandbox_id", rec.ID, "err", err)
		}
		includeUnknownLost := rec.TerminationReason == ReasonPodLost || rec.TerminationReason == ReasonOOMKilled
		if err := s.store.MarkSandboxExecsLostOnPodLoss(ctx, rec.ID, includeUnknownLost, s.now()); err != nil {
			s.logger.Error("mark non-terminal execs lost after pod cleanup failed", "sandbox_id", rec.ID, "err", err)
		}
		rec.resetCleanupWindow(s.now())
	}

	if !rec.SecretCleaned {
		if !s.cleanupResource(ctx, *rec, s.secretHandle(*rec, true), nil) {
			return false
		}
		rec.SecretCleaned = true
		rec.resetCleanupWindow(s.now())
	}

	return true
}

// reconcileGatewayAuthCleanup converges gateway authorization cleanup in one place:
//   - Already cleaned / unstarted / rejected -> mark cleaned immediately.
//   - Past deadlineAt -> mark cleaned immediately without contacting gateway.
//   - Before deadlineAt -> bounded Revoke (<= 2s). OpSucceeded clears on Revoke 200 OK;
//     OpUnknown never clears on DELETE 200 OK (prior DELETE cannot fence a delayed PUT).
func (s *Service) reconcileGatewayAuthCleanup(ctx context.Context, rec *Sandbox, physicalDone bool) bool {
	if rec.GatewayAuthCleaned {
		return true
	}
	if !daemonv1.NetworkRequiresGateway(rec.Network) || rec.GatewayAuthOp == OpNeverStarted || rec.GatewayAuthOp == OpRejected {
		if err := s.store.MarkSandboxGatewayAuthCleaned(ctx, rec.ID, s.now()); err != nil {
			s.logger.Error("mark sandbox gateway auth cleaned failed", "sandbox_id", rec.ID)
			return false
		}
		rec.GatewayAuthCleaned = true
		return true
	}

	if rec.DeadlineAt != "" {
		if deadlineAt, err := parseTimestamp(rec.DeadlineAt); err == nil && !s.now().Before(deadlineAt) {
			if err := s.store.MarkSandboxGatewayAuthCleaned(ctx, rec.ID, s.now()); err != nil {
				s.logger.Error("mark expired sandbox gateway auth cleaned failed", "sandbox_id", rec.ID)
				return false
			}
			rec.GatewayAuthCleaned = true
			return true
		}
	}

	if s.gateway != nil && ctx.Err() == nil {
		gwCtx, cancel := context.WithTimeout(ctx, s.gatewayCleanupTimeout())
		res := s.gateway.RevokeSandboxAuthorization(gwCtx, sandboxGatewayAuthID(rec.ID))
		cancel()
		if rec.GatewayAuthOp == OpSucceeded && res.Outcome == OpSucceeded {
			if err := s.store.MarkSandboxGatewayAuthCleaned(ctx, rec.ID, s.now()); err != nil {
				s.logger.Error("mark revoked sandbox gateway auth cleaned failed", "sandbox_id", rec.ID)
				return false
			}
			rec.GatewayAuthCleaned = true
			return true
		}
	}

	if physicalDone && s.pastUnresolvedWindow(*rec) {
		detail := "gateway authorization registration outcome unknown; retaining cleanup obligation until confirmed or expired"
		if rec.GatewayAuthOp == OpSucceeded {
			detail = "gateway authorization revocation unreachable; retaining cleanup obligation until revoked or expired"
		}
		s.flagUnresolved(ctx, *rec, detail)
	}
	return false
}

func (s *Service) attributeTerminatingPod(ctx context.Context, rec *Sandbox) bool {
	if rec.PodOp == OpNeverStarted || rec.PodOp == OpRejected {
		reason := s.fallbackTerminationReason(*rec)
		if err := s.store.SetSandboxTerminationReasonIfUnset(ctx, rec.ID, reason, s.now()); err != nil {
			s.logger.Error("set sandbox termination reason failed", "sandbox_id", rec.ID)
			return false
		}
		rec.TerminationReason = reason
		return true
	}

	obs, err := s.runtime.GetPodForCleanup(ctx, rec.ID)
	if err != nil {
		if s.pastUnresolvedWindow(*rec) {
			s.flagUnresolved(ctx, *rec, "cluster observation error during Pod cleanup attribution; manual verification required")
		}
		return false
	}

	if rec.PodOp == OpUnknown {
		switch classifyObjectPresence(
			objectObservation{Exists: obs.Exists, UID: obs.UID, Owned: obs.Owned, CreationID: obs.CreationID},
			"", rec.CreationID,
		) {
		case presenceOwnedMatch:
			if err := s.store.RecordPodOutcome(ctx, rec.ID, OpSucceeded, obs.UID, false, s.now()); err != nil {
				s.logger.Error("record sandbox cleanup Pod claim failed", "sandbox_id", rec.ID)
				return false
			}
			if err := s.store.ClearSandboxUnresolved(ctx, rec.ID, s.now()); err != nil {
				s.logger.Error("clear sandbox unresolved failed", "sandbox_id", rec.ID)
				return false
			}
			rec.PodOp = OpSucceeded
			rec.PodUID = obs.UID
			rec.resetCleanupWindow(s.now())
		case presenceForeignUnknown:
			s.flagUnresolved(ctx, *rec, "foreign Pod occupies expected sandbox name; manual verification required")
			return false
		default:
			// Unknown Pod still 404: never guess reason or mark cleaned.
			if s.pastUnresolvedWindow(*rec) {
				s.flagUnresolved(ctx, *rec, "Pod creation outcome unknown and not currently observed; retaining slot for manual inspection")
			}
			return false
		}
	}

	if rec.PodUID == "" {
		if s.pastUnresolvedWindow(*rec) {
			s.flagUnresolved(ctx, *rec, "Pod marked succeeded without recorded UID; manual verification required")
		}
		return false
	}

	presence := classifyObjectPresence(
		objectObservation{Exists: obs.Exists, UID: obs.UID, Owned: obs.Owned, CreationID: obs.CreationID},
		rec.PodUID, rec.CreationID,
	)
	var reason string
	switch presence {
	case presenceAbsent, presenceReplaced:
		reason = ReasonPodLost
	case presenceTamperedSameUID:
		s.flagUnresolved(ctx, *rec, "Pod with recorded UID lost ownership labels or creation-id; manual verification required")
		return false
	case presenceInvalidObservation:
		if s.pastUnresolvedWindow(*rec) {
			s.flagUnresolved(ctx, *rec, "Pod observation missing UID during cleanup; manual verification required")
		}
		return false
	case presenceOwnedMatch:
		deadlineAt, _ := parseTimestamp(rec.DeadlineAt)
		if obs.ContainerTerminated || obs.Phase == PodPhaseFailed || obs.Phase == PodPhaseSucceeded {
			fallback := ReasonPodLost
			if rec.ReadyAt == "" {
				fallback = ReasonProvisioningFailed
			}
			reason = classifyKubeletTermination(obs, deadlineAt, fallback)
		} else if obs.Deleting {
			reason = ReasonPodLost
		} else if rec.ReadyAt == "" && !deadlineAt.IsZero() && s.now().Before(deadlineAt) {
			reason = ReasonProvisioningTimeout
		} else {
			reason = ReasonDeadlineExceeded
		}
	}

	if err := s.store.SetSandboxTerminationReasonIfUnset(ctx, rec.ID, reason, s.now()); err != nil {
		s.logger.Error("set sandbox termination reason failed", "sandbox_id", rec.ID)
		return false
	}
	rec.TerminationReason = reason
	return true
}

func (s *Service) fallbackTerminationReason(rec Sandbox) string {
	if rec.CancelRequestedAt != "" {
		if rec.ReadyAt == "" {
			return ReasonCancelledDuringProvisioning
		}
		return ReasonDeletedByCaller
	}
	deadlineAt, _ := parseTimestamp(rec.DeadlineAt)
	provDeadlineAt, _ := parseTimestamp(rec.ProvisioningDeadlineAt)
	now := s.now()
	if rec.ReadyAt == "" && !deadlineAt.IsZero() && now.Before(deadlineAt) {
		if !provDeadlineAt.IsZero() && !now.Before(provDeadlineAt) {
			return ReasonProvisioningTimeout
		}
		return ReasonProvisioningFailed
	}
	return ReasonDeadlineExceeded
}

func (s *Service) tryGracefulStopPod(ctx context.Context, rec Sandbox, podUID string) {
	obs, err := s.runtime.GetPodForCleanup(ctx, rec.ID)
	if err != nil || !obs.Exists || !obs.Owned || obs.UID != podUID || obs.CreationID != rec.CreationID {
		return
	}
	if obs.Deleting || obs.ContainerTerminated || obs.Phase != PodPhaseRunning || obs.IP == "" {
		return
	}
	stopCtx, cancel := context.WithTimeout(ctx, gracefulStopBudget)
	defer cancel()
	grace := daemonv1.DefaultGraceSeconds
	_, _ = s.runtime.StopDaemon(stopCtx, rec.ID, podUID, daemonv1.StopRequest{
		Reason:             mapStopReason(rec.TerminationReason),
		GracePeriodSeconds: &grace,
	})
}

func (s *Service) cleanupResource(
	ctx context.Context,
	rec Sandbox,
	h resourceHandle,
	beforeDelete func(context.Context, Sandbox, string),
) bool {
	switch h.op {
	case OpNeverStarted, OpRejected:
		if err := h.markClean(ctx); err != nil {
			s.logger.Error("mark sandbox resource cleaned failed", "sandbox_id", rec.ID, "resource", h.kind)
			return false
		}
		return true

	case OpUnknown:
		obs, err := h.get(ctx)
		if err != nil {
			if s.pastUnresolvedWindow(rec) {
				s.flagUnresolved(ctx, rec, "cluster observation error while resolving unknown "+h.kind+"; manual verification required")
			}
			return false
		}
		switch classifyObjectPresence(obs, "", h.creationID) {
		case presenceOwnedMatch:
			if err := h.recordOp(ctx, OpSucceeded, obs.UID, false); err != nil {
				s.logger.Error("record sandbox cleanup resource claim failed", "sandbox_id", rec.ID, "resource", h.kind)
				return false
			}
			if err := s.store.ClearSandboxUnresolved(ctx, rec.ID, s.now()); err != nil {
				s.logger.Error("clear sandbox unresolved failed", "sandbox_id", rec.ID)
				return false
			}
			rec.resetCleanupWindow(s.now())
			h.op = OpSucceeded
			h.uid = obs.UID
			// Proceed to delete our newly proven UID below.
		case presenceForeignUnknown:
			s.flagUnresolved(ctx, rec, "foreign "+h.kind+" occupies expected sandbox name; manual verification required")
			return false
		default:
			// 404 while op=unknown: NEVER treat 404 or elapsed time as proof of absence.
			if s.pastUnresolvedWindow(rec) {
				s.flagUnresolved(ctx, rec, h.kind+" creation outcome unknown and not currently observed; retaining slot for manual inspection")
			}
			return false
		}
	}

	// OpSucceeded with known h.uid: observe -> validate -> delete by UID -> re-observe confirm gone.
	if h.uid == "" {
		if s.pastUnresolvedWindow(rec) {
			s.flagUnresolved(ctx, rec, h.kind+" marked succeeded without recorded UID; manual verification required")
		}
		return false
	}

	obs, err := h.get(ctx)
	if err != nil {
		if s.pastUnresolvedWindow(rec) {
			s.flagUnresolved(ctx, rec, "cluster observation error during "+h.kind+" cleanup; manual verification required")
		}
		return false
	}
	switch classifyObjectPresence(obs, h.uid, h.creationID) {
	case presenceAbsent, presenceReplaced:
		if err := h.markClean(ctx); err != nil {
			s.logger.Error("mark sandbox resource cleaned failed", "sandbox_id", rec.ID, "resource", h.kind)
			return false
		}
		return true
	case presenceTamperedSameUID:
		// Same recorded UID still exists without matching ownership labels or creation-id:
		// NEVER delete and NEVER mark cleaned or release active slot.
		s.flagUnresolved(ctx, rec, h.kind+" with recorded UID lost ownership labels or creation-id; manual verification required")
		return false
	case presenceInvalidObservation:
		if s.pastUnresolvedWindow(rec) {
			s.flagUnresolved(ctx, rec, h.kind+" observation missing UID during cleanup; manual verification required")
		}
		return false
	}

	if obs.Deleting {
		if s.pastUnresolvedWindow(rec) {
			s.flagUnresolved(ctx, rec, h.kind+" deletion still pending; manual verification required")
		}
		return false
	}
	if beforeDelete != nil {
		beforeDelete(ctx, rec, h.uid)
	}

	del := h.del(ctx, h.uid)
	if del.Gone {
		// Authoritative 404 from K8s DELETE or pre-check Get.
		if err := h.markClean(ctx); err != nil {
			s.logger.Error("mark sandbox resource cleaned failed", "sandbox_id", rec.ID, "resource", h.kind)
			return false
		}
		return true
	}

	// For UIDMismatch (could be 409 conflict, lost labels on SAME UID, or substitute UID)
	// AND for accepted Delete (Gone=false, could be gone synchronously or stuck on finalizer):
	// ALWAYS re-observe and arbitrate via classifyObjectPresence!
	if del.UIDMismatch || del.Outcome == OpSucceeded {
		postObs, postErr := h.get(ctx)
		if postErr != nil {
			if s.pastUnresolvedWindow(rec) {
				s.flagUnresolved(ctx, rec, "cluster observation error confirming "+h.kind+" deletion; manual verification required")
			}
			return false
		}
		switch classifyObjectPresence(postObs, h.uid, h.creationID) {
		case presenceAbsent, presenceReplaced:
			if err := h.markClean(ctx); err != nil {
				s.logger.Error("mark sandbox resource cleaned failed", "sandbox_id", rec.ID, "resource", h.kind)
				return false
			}
			return true
		case presenceTamperedSameUID:
			s.flagUnresolved(ctx, rec, h.kind+" with recorded UID still exists after delete conflict without ownership labels; manual verification required")
			return false
		default:
			// Still present (e.g. finalizer / terminating / conflict with live same UID).
			if s.pastUnresolvedWindow(rec) {
				s.flagUnresolved(ctx, rec, h.kind+" deletion accepted or conflicted but object remains present; manual verification required")
			}
			return false
		}
	}

	if s.pastUnresolvedWindow(rec) {
		s.flagUnresolved(ctx, rec, h.kind+" deletion did not converge; manual verification required")
	}
	return false
}

// Mirror the persisted stage change before continuing cleanup in the same pass.
func (rec *Sandbox) resetCleanupWindow(now time.Time) {
	rec.UnresolvedSince = ""
	rec.UnresolvedDetail = ""
	rec.UpdatedAt = FormatTimestamp(now)
}

func (s *Service) pastUnresolvedWindow(rec Sandbox) bool {
	if rec.UnresolvedSince != "" {
		return true
	}
	ref, err := parseTimestamp(rec.UpdatedAt)
	if err != nil {
		return true
	}
	return !s.now().Before(ref.Add(s.unresolvedWindow))
}

func (s *Service) flagUnresolved(ctx context.Context, rec Sandbox, detail string) {
	changed, err := s.store.MarkSandboxUnresolved(ctx, rec.ID, detail, s.now())
	if err != nil {
		s.logger.Error("mark sandbox unresolved failed", "sandbox_id", rec.ID)
		return
	}
	if changed {
		// Sanitized operator-visible warning (no secrets, no Pod IP, no raw K8s error text).
		s.logger.Warn("sandbox cleanup requires manual verification",
			"sandbox_id", rec.ID,
			"caller_id", rec.CallerID,
			"state", rec.State,
			"pod_name", rec.PodName,
			"pod_op", rec.PodOp,
			"secret_name", rec.SecretName,
			"secret_op", rec.SecretOp,
			"detail", detail,
		)
	}
}

func classifyKubeletTermination(obs ObservedPod, deadlineAt time.Time, fallback string) string {
	if obs.TerminationReason == "OOMKilled" {
		return ReasonOOMKilled
	}
	if obs.ExitCode == daemonv1.ExitCodeDeadlineExceeded ||
		obs.PodReason == "DeadlineExceeded" ||
		(!obs.FinishedAt.IsZero() && !obs.FinishedAt.Before(deadlineAt)) {
		return ReasonDeadlineExceeded
	}
	return fallback
}

func mapStopReason(termReason string) string {
	switch termReason {
	case ReasonIdleTimeout:
		return daemonv1.StopReasonReclaimIdleFenced
	case ReasonDeadlineExceeded:
		return daemonv1.StopReasonDeadlineExceeded
	case ReasonWriteFenceTimeout:
		return daemonv1.StopReasonWriteFenceTimeout
	default:
		return daemonv1.StopReasonDeletedByCaller
	}
}
