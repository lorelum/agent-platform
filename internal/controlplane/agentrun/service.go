package agentrun

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
	"golang.org/x/sync/errgroup"
)

var (
	ErrUnavailable                = errors.New("Agent Run dispatch unavailable")
	ErrPodReplaced                = errors.New("Agent Run Worker Pod was replaced")
	ErrStartRejected              = errors.New("Worker rejected Agent Run start")
	ErrStartUnclaimed             = errors.New("Worker rejected Agent Run before claim")
	ErrCustomAdmissionRevoked     = errors.New("Worker Custom admission revoked")
	ErrPolicyOverridesUnavailable = errors.New(FailurePolicyOverridesUnavailable)
)

// FailureStartUnclaimed is persisted only for a definitive start refusal.
const FailureStartUnclaimed = "worker_start_rejected_before_claim"

// FailureSaveReportUnavailable is recorded by CP before sending Start.
const FailureSaveReportUnavailable = "worker_save_report_unavailable"

// FailureRunCommandsUnavailable is recorded by CP before sending Start.
const FailureRunCommandsUnavailable = "worker_run_commands_unavailable"

// FailureCustomRuntimeUnavailable is a definitive pre-Start incompatibility.
const FailureCustomRuntimeUnavailable = "worker_custom_runtime_unavailable"

const FailureThinkingLevelUnavailable = "worker_thinking_level_unavailable"

const FailurePolicyOverridesUnavailable = "worker_tool_policy_overrides_unavailable"

type Target interface {
	PodUID() string
	Start(context.Context, wire.Manifest) (wire.Observation, error)
	Observe(context.Context, string) (wire.Observation, error)
}

type Workers interface {
	Target(context.Context, Job) (Target, error)
}

type Service struct {
	store        Store
	workers      Workers
	logger       *slog.Logger
	wake         chan struct{}
	scheduleWake chan struct{}
	secrets      WebhookSecrets
	releases     releaseWorkers
	changes      conversationChanges
}

func New(store Store, workers Workers, logger *slog.Logger) *Service {
	return &Service{store: store, workers: workers, logger: logger, wake: make(chan struct{}, 1), scheduleWake: make(chan struct{}, 1),
		changes: conversationChanges{next: make(chan struct{})}}
}

func (s *Service) Publish(ctx context.Context, owner, id string, definition Definition) (Version, error) {
	if definition.RuntimeVersion != "" {
		return Version{}, fmt.Errorf("runtimeVersion is reserved for managed profiles: %w", apperr.ErrInvalid)
	}
	if len(definition.NativeTools) != 0 {
		return Version{}, fmt.Errorf("nativeTools require a managed profile: %w", apperr.ErrInvalid)
	}
	if err := definition.Validate(id); err != nil {
		return Version{}, err
	}
	return s.store.PublishRunDefinition(ctx, owner, id, definition)
}

func (s *Service) Submit(ctx context.Context, owner string, input Submission) (Receipt, error) {
	if err := input.Validate(); err != nil {
		return Receipt{}, err
	}
	if s.workers == nil {
		receipt, err := s.store.ReplayAgentRun(ctx, owner, input)
		if errors.Is(err, apperr.ErrNotFound) {
			return Receipt{}, ErrUnavailable
		}
		return receipt, err
	}
	receipt, fresh, err := s.store.AcceptAgentRun(ctx, owner, input, false)
	if errors.Is(err, ErrPolicyOverridesUnavailable) {
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		caps, probeErr := s.ConversationCapabilities(probeCtx, Scope{Owner: owner, WorkerID: input.WorkerID})
		cancel()
		// Recheck the latest scoped definition and receipt after leaving the
		// transaction for the Worker probe.
		receipt, fresh, err = s.store.AcceptAgentRun(ctx, owner, input, probeErr == nil && caps.PolicyOverrides)
	}
	if err == nil {
		if fresh {
			s.notifyConversation()
		}
		s.wakeDispatcher()
	}
	return receipt, err
}

func (s *Service) Get(ctx context.Context, owner, id string) (Run, error) {
	if !wire.ValidID(id) {
		return Run{}, apperr.ErrNotFound
	}
	r, err := s.store.GetAgentRun(ctx, owner, id)
	if err != nil {
		return r, err
	}
	r.Trigger, err = s.store.RunTrigger(ctx, owner, id)
	return r, err
}

func (s *Service) ListRuns(ctx context.Context, owner, worker, cursor string, limit int) (RunPage, error) {
	if limit < 1 || limit > 100 || (cursor != "" && !wire.ValidID(cursor)) {
		return RunPage{}, fmt.Errorf("invalid Run history cursor or limit: %w", apperr.ErrInvalid)
	}
	return s.store.ListAgentRuns(ctx, owner, worker, cursor, limit)
}

// Serve owns dispatch and observation independently of public HTTP requests.
// It joins all in-flight work before returning to the process owner.
func (s *Service) Serve(ctx context.Context) {
	if s.workers == nil {
		return
	}
	ticks := time.NewTicker(2 * time.Second)
	defer ticks.Stop()
	for ctx.Err() == nil {
		s.reconcile(ctx)
		select {
		case <-ctx.Done():
		case <-ticks.C:
		case <-s.wake:
		}
	}
}

func (s *Service) reconcile(ctx context.Context) {
	jobs, err := s.store.PendingAgentRuns(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Error("list pending Agent Runs", "err", err)
		}
		return
	}
	var work errgroup.Group
	work.SetLimit(8)
	for _, job := range jobs {
		if ctx.Err() != nil {
			break
		}
		work.Go(func() error {
			if err := s.step(ctx, job); err != nil && ctx.Err() == nil {
				s.logger.Warn("reconcile Agent Run", "runId", job.RunID, "err", err)
			}
			return nil
		})
	}
	_ = work.Wait()
}

func (s *Service) step(parent context.Context, job Job) error {
	const phaseTimeout = 6 * time.Second
	// Discovery performs several Kubernetes reads through the shared limiter;
	// a full batch may need more than a single Worker RPC's budget.
	targetAt := time.Now()
	ctx, cancel := context.WithTimeout(parent, 12*time.Second)
	target, err := s.workers.Target(ctx, job)
	cancel()
	targetElapsed := time.Since(targetAt)
	if err != nil {
		switch {
		case job.Status == Accepted && (errors.Is(err, apperr.ErrNotFound) || errors.Is(err, apperr.ErrConflict) || errors.Is(err, ErrPodReplaced) || time.Since(job.AcceptedAt) > time.Minute):
			return errors.Join(s.store.RecordAgentRun(parent, job, Failed, "", "worker_unavailable_before_start"), fmt.Errorf("resolve Worker before Start: %w", err))
		case job.Status != Accepted && errors.Is(err, ErrPodReplaced):
			return s.store.RecordAgentRun(parent, job, Unknown, "", "worker_pod_replaced")
		case job.Status != Accepted && time.Since(job.DispatchAt) > wire.RunTimeout+time.Minute:
			return errors.Join(s.store.RecordAgentRun(parent, job, Unknown, "", FailureObservationUnavailable), fmt.Errorf("resolve bound Worker: %w", err))
		}
		s.logger.Debug("Agent Run Worker target unavailable", "runId", job.RunID, "status", job.Status, "elapsed", targetElapsed, "err", err)
		return nil
	}
	var obs wire.Observation
	if job.Status == Accepted {
		reportTarget, supportsReports := target.(artifactTarget)
		if supportsReports {
			job.VolumeUID = reportTarget.ReportVolumeUID()
		}
		if runtime, ok := target.(interface{ CustomRuntimeVersion() string }); ok {
			job.ObservedRuntimeVersion = runtime.CustomRuntimeVersion()
		}
		bindAt := time.Now()
		ctx, cancel = context.WithTimeout(parent, phaseTimeout)
		version, bound, bindErr := s.store.BindAgentRun(ctx, job, target.PodUID())
		cancel()
		bindElapsed := time.Since(bindAt)
		if errors.Is(bindErr, ErrCustomAdmissionRevoked) {
			return s.store.RecordAgentRun(parent, job, Failed, "", "custom_admission_revoked_before_start")
		}
		if bindErr != nil {
			return bindErr
		}
		if !bound {
			if time.Since(job.AcceptedAt) > time.Minute {
				return s.store.RecordAgentRun(parent, job, Failed, "", "worker_unavailable_before_start")
			}
			return nil
		}
		job.Status, job.PodUID, job.Revision, job.ContentID = Dispatching, target.PodUID(), version.Revision, version.ContentID
		job.DispatchAt = time.Now()
		job.RequiredRuntimeVersion = version.RuntimeVersion
		cmd, commandErr := wire.ParseRunCommand(job.Input)
		if commandErr == nil && cmd.Kind == "tool" && cmd.Name == wire.ReportTool &&
			version.RuntimeVersion == customruntime.Version && job.Mode == wire.Unattended &&
			version.ToolPolicies[wire.ReportTool] == "ask" {
			return s.store.RecordAgentRun(parent, job, Failed, "", wire.ReportApprovalRequiredBeforePrompt)
		}
		if version.RuntimeVersion != "" && !customruntime.Compatible(version.RuntimeVersion, job.ObservedRuntimeVersion) {
			return s.store.RecordAgentRun(parent, job, Failed, "", FailureCustomRuntimeUnavailable)
		}
		if version.RuntimeVersion == customruntime.Version && customruntime.RequiresPolicyOverrides(version.ToolPolicies, version.MCPTools) {
			capable, ok := target.(interface{ SupportsPolicyOverrides() bool })
			if !ok || !capable.SupportsPolicyOverrides() {
				return s.store.RecordAgentRun(parent, job, Failed, "", FailurePolicyOverridesUnavailable)
			}
		}
		if version.ThinkingLevel != "" {
			capable, ok := target.(interface{ SupportsThinkingLevel() bool })
			if !ok || !capable.SupportsThinkingLevel() {
				return s.store.RecordAgentRun(parent, job, Failed, "", FailureThinkingLevelUnavailable)
			}
		}
		if job.RequiresReport && (!version.NeedsReportVolume(job.Mode) || version.RuntimeVersion != customruntime.LegacyVersion && version.ToolPolicies[wire.ReportTool] != "allow") {
			return s.store.RecordAgentRun(parent, job, Failed, "", FailureSaveReportUnavailable)
		}
		if commandErr == nil {
			selected := true
			switch cmd.Kind {
			case "tool":
				if version.RuntimeVersion != customruntime.Version {
					selected = cmd.Name == wire.ReportTool
				} else {
					policy := version.ToolPolicies[cmd.Name]
					selected = slices.Contains(version.NativeTools, cmd.Name) ||
						slices.Contains(version.Tools, cmd.Name) && (policy == "allow" || policy == "ask")
				}
			case "skill":
				if version.RuntimeVersion == customruntime.Version {
					_, selected = version.Skills[cmd.Name]
				}
			}
			if !selected {
				return s.store.RecordAgentRun(parent, job, Failed, "", wire.RunCommandNotSelected)
			}
		}
		manifest := wire.Manifest{ConversationID: job.ConversationID, RunID: job.RunID,
			DefinitionID: version.DefinitionID, Revision: version.Revision, ContentID: version.ContentID,
			Model: version.Model, ThinkingLevel: version.ThinkingLevel, SystemInstructions: version.SystemInstructions, Tools: version.Tools, Input: job.Input,
			PreviousRunID: job.PreviousRunID, NativeTools: version.NativeTools, Skills: version.Skills, MCPTools: version.MCPTools, RuntimeVersion: version.RuntimeVersion, ToolPolicies: version.ToolPolicies}
		if version.RuntimeVersion != "" || len(version.MCPTools) != 0 || len(version.Tools) != 0 {
			manifest.Mode = job.Mode
		}
		if manifest.RequiresRunCommandsV2() && !supportsRunCommandsV2(target) {
			return s.store.RecordAgentRun(parent, job, Failed, "", FailureRunCommandsUnavailable)
		}
		if version.NeedsReportVolume(job.Mode) {
			if job.VolumeUID == "" {
				return s.store.RecordAgentRun(parent, job, Failed, "", FailureSaveReportUnavailable)
			}
			manifest.VolumeUID = job.VolumeUID
		}
		if manifest.RequiresRunCommands() {
			capable, ok := target.(interface{ SupportsRunCommands() bool })
			if !supportsRunCommandsV2(target) && (!ok || !capable.SupportsRunCommands()) {
				return s.store.RecordAgentRun(parent, job, Failed, "", FailureRunCommandsUnavailable)
			}
		}
		// Only the Start RPC owns this budget. Target discovery and the binding
		// transaction must not leave a persisted dispatch with no time to send.
		ctx, cancel = context.WithTimeout(parent, phaseTimeout)
		startAt := time.Now()
		obs, err = target.Start(ctx, manifest)
		cancel()
		startElapsed := time.Since(startAt)
		if err == nil || errors.Is(err, ErrStartRejected) || errors.Is(err, ErrStartUnclaimed) {
			s.logger.Debug("Agent Run Start completed", "runId", job.RunID, "targetElapsed", targetElapsed, "bindElapsed", bindElapsed, "startElapsed", startElapsed, "err", err)
		}
		if errors.Is(err, ErrStartUnclaimed) {
			return s.store.RecordAgentRun(parent, job, Failed, "", FailureStartUnclaimed)
		}
		if errors.Is(err, ErrStartRejected) {
			return s.store.RecordAgentRun(parent, job, Failed, "", "worker_rejected_start")
		}
		if err != nil {
			// Next pass queries this exact Run and Pod. Never replay an uncertain Start.
			return fmt.Errorf("Agent Run Start unconfirmed on Pod %s (target %s, bind %s, start %s): %w", job.PodUID, targetElapsed, bindElapsed, startElapsed, err)
		}
	} else {
		ctx, cancel = context.WithTimeout(parent, phaseTimeout)
		if reader, ok := target.(interface {
			ObserveEvents(context.Context, string, int64) (wire.Observation, error)
		}); ok {
			obs, err = reader.ObserveEvents(ctx, job.RunID, job.WorkerCursor)
		} else {
			obs, err = target.Observe(ctx, job.RunID)
		}
		cancel()
		if err != nil {
			if time.Since(job.DispatchAt) > wire.RunTimeout+time.Minute {
				failure := FailureObservationUnavailable
				if errors.Is(err, ErrUnclaimed) {
					// An unfenced GET does not exclude a delayed or interrupted Start.
					failure = FailureClaimUnconfirmed
				}
				return errors.Join(s.store.RecordAgentRun(parent, job, Unknown, "", failure), fmt.Errorf("observe bound Worker: %w", err))
			}
			if !errors.Is(err, ErrUnclaimed) {
				s.logger.Debug("Agent Run Worker observation unavailable", "runId", job.RunID, "err", err)
			}
			return nil
		}
	}
	const maxPages = 4
	for page := 1; ; page++ {
		committed, err := s.recordObservation(parent, job, obs)
		if err != nil || !committed || !obs.MoreEvents || page == maxPages {
			return err
		}
		reader, ok := target.(interface {
			ObserveEvents(context.Context, string, int64) (wire.Observation, error)
		})
		if !ok {
			return fmt.Errorf("paginated observation requires Worker event reader")
		}
		job.WorkerCursor = obs.EventCursor
		ctx, cancel = context.WithTimeout(parent, phaseTimeout)
		obs, err = reader.ObserveEvents(ctx, job.RunID, job.WorkerCursor)
		cancel()
		if err != nil {
			return err
		}
	}
}

func supportsRunCommandsV2(target Target) bool {
	capable, ok := target.(interface{ SupportsRunCommandsV2() bool })
	return ok && capable.SupportsRunCommandsV2()
}

func (s *Service) recordObservation(parent context.Context, job Job, obs wire.Observation) (bool, error) {
	if obs.RunID != job.RunID || obs.PodUID != job.PodUID || obs.Revision != job.Revision || obs.ContentID != job.ContentID || obs.RuntimeVersion != job.RequiredRuntimeVersion {
		if time.Since(job.DispatchAt) > wire.RunTimeout+time.Minute {
			return false, s.store.RecordAgentRun(parent, job, Unknown, "", "worker_observation_identity_mismatch")
		}
		return false, fmt.Errorf("worker observation differs from bound Run identity")
	}
	if len(obs.Artifacts) != 0 && (job.VolumeUID == "" || !validArtifacts(obs.Artifacts)) {
		return false, fmt.Errorf("%w: invalid Worker artifact list", ErrArtifactUnavailable)
	}
	cursor := job.WorkerCursor
	for _, e := range obs.Events {
		cursor++
		if e.Seq != cursor || e.RunID != job.RunID || e.ID == "" ||
			(e.Type != "user" && e.Type != "assistant" && e.Type != "tool" && e.Type != "permission") {
			return false, fmt.Errorf("invalid Worker transcript event")
		}
	}
	if (obs.EventCursor != 0 || len(obs.Events) > 0) && obs.EventCursor != cursor || obs.MoreEvents && cursor == job.WorkerCursor {
		return false, fmt.Errorf("invalid Worker transcript cursor")
	}
	if obs.MoreEvents {
		return s.store.RecordRunObservation(parent, job, job.Status, "", "", obs.Events, obs.Artifacts...)
	}
	switch obs.Status {
	case wire.Starting, wire.Running:
		if time.Since(job.DispatchAt) > wire.RunTimeout+time.Minute {
			return false, s.store.RecordAgentRun(parent, job, Unknown, "", "worker_completion_unconfirmed")
		}
		status := job.Status
		if obs.Status == wire.Running {
			status = Running
		}
		return s.store.RecordRunObservation(parent, job, status, "", "", obs.Events, obs.Artifacts...)
	case wire.Succeeded:
		return s.store.RecordRunObservation(parent, job, Succeeded, obs.Report, "", obs.Events, obs.Artifacts...)
	case wire.Failed, wire.Unknown, wire.Cancelled:
		switch obs.Failure {
		case FailureThinkingLevelUnavailable, FailureCustomRuntimeUnavailable, FailureStartUnclaimed, FailureSaveReportUnavailable, FailureRunCommandsUnavailable, FailureReleaseUnclaimed, FailureClaimUnconfirmed, FailureObservationUnavailable:
			obs.Failure = "runner_failed"
		}
		return s.store.RecordRunObservation(parent, job, obs.Status, "", obs.Failure, obs.Events, obs.Artifacts...)
	default:
		if time.Since(job.DispatchAt) > wire.RunTimeout+time.Minute {
			return false, s.store.RecordAgentRun(parent, job, Unknown, "", "worker_observation_invalid")
		}
		return false, fmt.Errorf("invalid Worker observation state")
	}
}
