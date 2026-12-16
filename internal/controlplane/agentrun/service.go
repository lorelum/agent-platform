package agentrun

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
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

// FailureSkillDirsUnavailable is recorded by CP before Start when a Worker lacks directory skill support.
const FailureSkillDirsUnavailable = "worker_skill_dirs_unavailable"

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
	eventHub     conversationEventHub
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
			s.notifyConversationEvents(receipt.ConversationID)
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
	for ctx.Err() == nil {
		pending, progressed, woken := s.reconcile(ctx)
		if woken {
			continue
		}
		wait := 2 * time.Second
		if pending > 0 {
			if progressed {
				wait = 100 * time.Millisecond
			} else {
				wait = 500 * time.Millisecond
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		case <-s.wake:
			timer.Stop()
		}
	}
}

func (s *Service) reconcile(ctx context.Context) (int, bool, bool) {
	// Drain any prior wake before reading pending Runs so a wake emitted after
	// PendingAgentRuns reliably interrupts in-flight long-polls for new work.
	select {
	case <-s.wake:
	default:
	}
	jobs, err := s.store.PendingAgentRuns(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Error("list pending Agent Runs", "err", err)
		}
		return 0, false, false
	}
	if len(jobs) == 0 {
		return 0, false, false
	}
	observeWindow := 2 * time.Second
	if len(jobs) > 1 {
		observeWindow = 1500 * time.Millisecond
	}
	obsCtx, cancelObs := context.WithCancel(ctx)
	var woken atomic.Bool
	reconcileDone := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-reconcileDone:
		case <-ctx.Done():
		case <-s.wake:
			woken.Store(true)
			cancelObs()
		}
	}()
	// Schedule newly accepted Runs ahead of already-bound observations so a full
	// batch of active long-polls cannot head-of-line block Start dispatch. Every
	// job in the slice still runs within this reconcile pass (no starvation).
	if len(jobs) > 1 {
		ordered := make([]Job, 0, len(jobs))
		for _, job := range jobs {
			if job.Status == Accepted {
				ordered = append(ordered, job)
			}
		}
		for _, job := range jobs {
			if job.Status != Accepted {
				ordered = append(ordered, job)
			}
		}
		jobs = ordered
	}
	var progressed atomic.Bool
	var work errgroup.Group
	work.SetLimit(8)
	for _, job := range jobs {
		if ctx.Err() != nil {
			break
		}
		// If a wake already interrupted passive observation, skip queuing further
		// bound observations in this aborted round so the next pass starts new work immediately.
		if job.Status != Accepted && obsCtx.Err() != nil {
			break
		}
		work.Go(func() error {
			didProgress, err := s.stepWithObserve(ctx, obsCtx, observeWindow, job)
			if didProgress {
				progressed.Store(true)
			}
			if err != nil && ctx.Err() == nil {
				s.logger.Warn("reconcile Agent Run", "runId", job.RunID, "err", err)
			}
			return nil
		})
	}
	_ = work.Wait()
	// Stop and join the watcher before reading woken so a wake consumed right
	// as work.Wait() returns is never dropped.
	close(reconcileDone)
	<-watchDone
	cancelObs()
	return len(jobs), progressed.Load(), woken.Load()
}

func (s *Service) step(parent context.Context, job Job) (bool, error) {
	return s.stepWithObserve(parent, parent, 2*time.Second, job)
}

func (s *Service) stepWithObserve(parent, obsParent context.Context, activeObserveWait time.Duration, job Job) (bool, error) {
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
			return true, errors.Join(s.recordAgentRun(parent, job, Failed, "", "worker_unavailable_before_start"), fmt.Errorf("resolve Worker before Start: %w", err))
		case job.Status != Accepted && errors.Is(err, ErrPodReplaced):
			return true, s.recordAgentRun(parent, job, Unknown, "", "worker_pod_replaced")
		case job.Status != Accepted && time.Since(job.DispatchAt) > wire.RunTimeout+time.Minute:
			return true, errors.Join(s.recordAgentRun(parent, job, Unknown, "", FailureObservationUnavailable), fmt.Errorf("resolve bound Worker: %w", err))
		}
		s.logger.Debug("Agent Run Worker target unavailable", "runId", job.RunID, "status", job.Status, "elapsed", targetElapsed, "err", err)
		return false, nil
	}
	var obs wire.Observation
	started := false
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
			return true, s.recordAgentRun(parent, job, Failed, "", "custom_admission_revoked_before_start")
		}
		if bindErr != nil {
			return false, bindErr
		}
		if !bound {
			if time.Since(job.AcceptedAt) > time.Minute {
				return true, s.recordAgentRun(parent, job, Failed, "", "worker_unavailable_before_start")
			}
			return false, nil
		}
		s.notifyConversationEvents(job.ConversationID)
		job.Status, job.PodUID, job.Revision, job.ContentID = Dispatching, target.PodUID(), version.Revision, version.ContentID
		job.DispatchAt = time.Now()
		job.RequiredRuntimeVersion = version.RuntimeVersion
		cmd, commandErr := wire.ParseRunCommand(job.Input)
		if commandErr == nil && cmd.Kind == "tool" && cmd.Name == wire.ReportTool &&
			version.RuntimeVersion == customruntime.Version && job.Mode == wire.Unattended &&
			version.ToolPolicies[wire.ReportTool] == "ask" {
			return true, s.recordAgentRun(parent, job, Failed, "", wire.ReportApprovalRequiredBeforePrompt)
		}
		if version.RuntimeVersion != "" && !customruntime.Compatible(version.RuntimeVersion, job.ObservedRuntimeVersion) {
			return true, s.recordAgentRun(parent, job, Failed, "", FailureCustomRuntimeUnavailable)
		}
		if version.RuntimeVersion == customruntime.Version && customruntime.RequiresPolicyOverrides(version.ToolPolicies, version.MCPTools) {
			capable, ok := target.(interface{ SupportsPolicyOverrides() bool })
			if !ok || !capable.SupportsPolicyOverrides() {
				return true, s.recordAgentRun(parent, job, Failed, "", FailurePolicyOverridesUnavailable)
			}
		}
		if version.ThinkingLevel != "" {
			capable, ok := target.(interface{ SupportsThinkingLevel() bool })
			if !ok || !capable.SupportsThinkingLevel() {
				return true, s.recordAgentRun(parent, job, Failed, "", FailureThinkingLevelUnavailable)
			}
		}
		if job.RequiresReport && (!version.NeedsReportVolume(job.Mode) || version.RuntimeVersion != customruntime.LegacyVersion && version.ToolPolicies[wire.ReportTool] != "allow") {
			return true, s.recordAgentRun(parent, job, Failed, "", FailureSaveReportUnavailable)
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
				return true, s.recordAgentRun(parent, job, Failed, "", wire.RunCommandNotSelected)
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
			return true, s.recordAgentRun(parent, job, Failed, "", FailureRunCommandsUnavailable)
		}
		if version.NeedsReportVolume(job.Mode) {
			if job.VolumeUID == "" {
				return true, s.recordAgentRun(parent, job, Failed, "", FailureSaveReportUnavailable)
			}
			manifest.VolumeUID = job.VolumeUID
		}
		if manifest.RequiresRunCommands() {
			capable, ok := target.(interface{ SupportsRunCommands() bool })
			if !supportsRunCommandsV2(target) && (!ok || !capable.SupportsRunCommands()) {
				return true, s.recordAgentRun(parent, job, Failed, "", FailureRunCommandsUnavailable)
			}
		}
		if manifest.RuntimeVersion == customruntime.Version && len(manifest.Skills) != 0 {
			capable, ok := target.(interface{ SupportsSkillDirs() bool })
			if !ok || !capable.SupportsSkillDirs() {
				downgraded := make(map[string]string, len(manifest.Skills))
				for name := range manifest.Skills {
					if !customruntime.IsLegacyV2InlineSkill(name) {
						return true, s.recordAgentRun(parent, job, Failed, "", FailureSkillDirsUnavailable)
					}
					// Older v2 Workers accept "" for legacy built-in skills and reject "dir:<name>".
					downgraded[name] = ""
				}
				manifest.Skills = downgraded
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
			return true, s.recordAgentRun(parent, job, Failed, "", FailureStartUnclaimed)
		}
		if errors.Is(err, ErrStartRejected) {
			return true, s.recordAgentRun(parent, job, Failed, "", "worker_rejected_start")
		}
		if err != nil {
			// Next pass queries this exact Run and Pod. Never replay an uncertain Start.
			return true, fmt.Errorf("Agent Run Start unconfirmed on Pod %s (target %s, bind %s, start %s): %w", job.PodUID, targetElapsed, bindElapsed, startElapsed, err)
		}
		started = true
	} else {
		return s.observeBoundTarget(parent, obsParent, activeObserveWait, target, job)
	}
	seenArtifacts := -1
	pageProgressed, _, _, err := s.recordObservationPages(parent, target, &job, obs, &seenArtifacts)
	return started || pageProgressed, err
}

func (s *Service) observeBoundTarget(parent, obsParent context.Context, observeWindow time.Duration, target Target, job Job) (bool, error) {
	const (
		phaseTimeout     = 6 * time.Second
		maxObserveCycles = 16
	)
	obsBase := parent
	if obsParent != nil {
		obsBase = obsParent
	}
	waiter, supportsWait := target.(interface {
		ObserveEventsWait(context.Context, string, int64, time.Duration) (wire.Observation, error)
	})
	reader, supportsEvents := target.(interface {
		ObserveEvents(context.Context, string, int64) (wire.Observation, error)
	})
	deadline := time.Now().Add(observeWindow)
	progressed := false
	seenArtifacts := -1
	for cycle := 0; cycle < maxObserveCycles; cycle++ {
		var obs wire.Observation
		var err error
		ctx, cancel := context.WithTimeout(obsBase, phaseTimeout)
		if supportsWait && observeWindow > 0 {
			rem := time.Until(deadline)
			if cycle > 0 && rem <= 0 {
				cancel()
				return progressed, nil
			}
			if rem < 0 {
				rem = 0
			}
			obs, err = waiter.ObserveEventsWait(ctx, job.RunID, job.WorkerCursor, rem)
		} else if supportsEvents {
			obs, err = reader.ObserveEvents(ctx, job.RunID, job.WorkerCursor)
		} else {
			obs, err = target.Observe(ctx, job.RunID)
		}
		cancel()
		if err != nil {
			// A wake canceled only the passive long-poll to dispatch newer work promptly;
			// do not treat it as an observation failure or claim timeout.
			if obsParent != nil && obsParent.Err() != nil && parent.Err() == nil {
				return true, nil
			}
			if time.Since(job.DispatchAt) > wire.RunTimeout+time.Minute {
				failure := FailureObservationUnavailable
				if errors.Is(err, ErrUnclaimed) {
					// An unfenced GET does not exclude a delayed or interrupted Start.
					failure = FailureClaimUnconfirmed
				}
				return true, errors.Join(s.recordAgentRun(parent, job, Unknown, "", failure), fmt.Errorf("observe bound Worker: %w", err))
			}
			if !errors.Is(err, ErrUnclaimed) {
				s.logger.Debug("Agent Run Worker observation unavailable", "runId", job.RunID, "err", err)
			}
			return progressed, nil
		}
		cycleProgressed, committed, terminal, recErr := s.recordObservationPages(parent, target, &job, obs, &seenArtifacts)
		if recErr != nil {
			return progressed || cycleProgressed, recErr
		}
		if terminal {
			return true, nil
		}
		if !committed {
			return progressed, nil
		}
		if cycleProgressed {
			progressed = true
		}
		// Reuse this already-verified Pod target only within the bounded observation window
		// when long-polling is active and progress arrived; exit immediately on quiet timeout
		// or non-wait drivers so K8s target discovery stays bounded at <= ~1 per window.
		if !supportsWait || observeWindow <= 0 || !cycleProgressed || time.Now().After(deadline) {
			return progressed, nil
		}
	}
	return progressed, nil
}

// recordObservationPages persists obs and up to maxPages-1 follow-up pages from
// the same Worker target, updating job cursor/status and tracking true progress.
func (s *Service) recordObservationPages(parent context.Context, target Target, job *Job, obs wire.Observation, seenArtifacts *int) (progressed, committed, terminal bool, err error) {
	const (
		phaseTimeout = 6 * time.Second
		maxPages     = 4
	)
	reader, supportsEvents := target.(interface {
		ObserveEvents(context.Context, string, int64) (wire.Observation, error)
	})
	for page := 1; ; page++ {
		ok, recErr := s.recordObservation(parent, *job, obs)
		if recErr != nil {
			return progressed, false, false, recErr
		}
		if !ok {
			return progressed, false, false, nil
		}
		if len(obs.Events) > 0 {
			job.WorkerCursor = obs.EventCursor
			progressed = true
		}
		if *seenArtifacts >= 0 && len(obs.Artifacts) > *seenArtifacts {
			progressed = true
		}
		if len(obs.Artifacts) > *seenArtifacts {
			*seenArtifacts = len(obs.Artifacts)
		}
		if !obs.MoreEvents {
			if obs.Status == wire.Running && job.Status != Running {
				job.Status = Running
				progressed = true
			}
			if obs.Status != wire.Starting && obs.Status != wire.Running {
				return true, true, true, nil
			}
			return progressed, true, false, nil
		}
		if page == maxPages {
			return progressed, true, false, nil
		}
		if !supportsEvents {
			return progressed, true, false, fmt.Errorf("paginated observation requires Worker event reader")
		}
		ctx, cancel := context.WithTimeout(parent, phaseTimeout)
		obs, err = reader.ObserveEvents(ctx, job.RunID, job.WorkerCursor)
		cancel()
		if err != nil {
			return progressed, true, false, err
		}
	}
}

func supportsRunCommandsV2(target Target) bool {
	capable, ok := target.(interface{ SupportsRunCommandsV2() bool })
	return ok && capable.SupportsRunCommandsV2()
}

func (s *Service) recordAgentRun(ctx context.Context, job Job, status, report, failure string) error {
	err := s.store.RecordAgentRun(ctx, job, status, report, failure)
	if err == nil {
		s.notifyConversationEvents(job.ConversationID)
	}
	return err
}

func (s *Service) recordObservation(parent context.Context, job Job, obs wire.Observation) (bool, error) {
	if obs.RunID != job.RunID || obs.PodUID != job.PodUID || obs.Revision != job.Revision || obs.ContentID != job.ContentID || obs.RuntimeVersion != job.RequiredRuntimeVersion {
		if time.Since(job.DispatchAt) > wire.RunTimeout+time.Minute {
			return false, s.recordAgentRun(parent, job, Unknown, "", "worker_observation_identity_mismatch")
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
			(e.Type != "user" && e.Type != "assistant" && e.Type != "tool" && e.Type != "permission") ||
			(e.TextDelta != nil && (e.Type != "assistant" || e.Text != nil)) {
			return false, fmt.Errorf("invalid Worker transcript event")
		}
	}
	if (obs.EventCursor != 0 || len(obs.Events) > 0) && obs.EventCursor != cursor || obs.MoreEvents && cursor == job.WorkerCursor {
		return false, fmt.Errorf("invalid Worker transcript cursor")
	}
	var (
		committed bool
		err       error
	)
	if obs.MoreEvents {
		committed, err = s.store.RecordRunObservation(parent, job, job.Status, "", "", obs.Events, obs.Artifacts...)
	} else {
		switch obs.Status {
		case wire.Starting, wire.Running:
			if time.Since(job.DispatchAt) > wire.RunTimeout+time.Minute {
				return false, s.recordAgentRun(parent, job, Unknown, "", "worker_completion_unconfirmed")
			}
			status := job.Status
			if obs.Status == wire.Running {
				status = Running
			}
			committed, err = s.store.RecordRunObservation(parent, job, status, "", "", obs.Events, obs.Artifacts...)
		case wire.Succeeded:
			committed, err = s.store.RecordRunObservation(parent, job, Succeeded, obs.Report, "", obs.Events, obs.Artifacts...)
		case wire.Failed, wire.Unknown, wire.Cancelled:
			switch obs.Failure {
			case FailureThinkingLevelUnavailable, FailureCustomRuntimeUnavailable, FailureStartUnclaimed, FailureSaveReportUnavailable, FailureRunCommandsUnavailable, FailureReleaseUnclaimed, FailureClaimUnconfirmed, FailureObservationUnavailable, FailureSkillDirsUnavailable:
				obs.Failure = "runner_failed"
			}
			committed, err = s.store.RecordRunObservation(parent, job, obs.Status, "", obs.Failure, obs.Events, obs.Artifacts...)
		default:
			if time.Since(job.DispatchAt) > wire.RunTimeout+time.Minute {
				return false, s.recordAgentRun(parent, job, Unknown, "", "worker_observation_invalid")
			}
			return false, fmt.Errorf("invalid Worker observation state")
		}
	}
	if err == nil && committed {
		s.notifyConversationEvents(job.ConversationID)
	}
	return committed, err
}
