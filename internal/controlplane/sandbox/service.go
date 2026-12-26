package sandbox

import (
	"context"
	"errors"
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
	revokeSem    chan struct{}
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
		revokeSem:              make(chan struct{}, cleanConc),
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
