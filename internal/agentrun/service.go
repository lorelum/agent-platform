package agentrun

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/apperr"
	"golang.org/x/sync/errgroup"
)

var (
	ErrUnavailable   = errors.New("Agent Run dispatch unavailable")
	ErrPodReplaced   = errors.New("Agent Run Worker Pod was replaced")
	ErrStartRejected = errors.New("Worker rejected Agent Run start")
)

type Target interface {
	PodUID() string
	Start(context.Context, wire.Manifest) (wire.Observation, error)
	Observe(context.Context, string) (wire.Observation, error)
}

type Workers interface {
	Target(context.Context, Job) (Target, error)
}

type Service struct {
	store   Store
	workers Workers
	logger  *slog.Logger
	wake    chan struct{}
}

func New(store Store, workers Workers, logger *slog.Logger) *Service {
	return &Service{store: store, workers: workers, logger: logger, wake: make(chan struct{}, 1)}
}

func (s *Service) Publish(ctx context.Context, owner, id string, definition Definition) (Version, error) {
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
	receipt, err := s.store.AcceptAgentRun(ctx, owner, input)
	if err == nil {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	return receipt, err
}

func (s *Service) Get(ctx context.Context, owner, id string) (Run, error) {
	if !wire.ValidID(id) {
		return Run{}, apperr.ErrNotFound
	}
	return s.store.GetAgentRun(ctx, owner, id)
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
	ctx, cancel := context.WithTimeout(parent, 6*time.Second)
	defer cancel()
	target, err := s.workers.Target(ctx, job)
	if err != nil {
		switch {
		case job.Status == Accepted && (errors.Is(err, apperr.ErrNotFound) || errors.Is(err, apperr.ErrConflict) || time.Since(job.AcceptedAt) > time.Minute):
			return s.store.RecordAgentRun(parent, job, Failed, "", "worker_unavailable_before_start")
		case job.Status != Accepted && errors.Is(err, ErrPodReplaced):
			return s.store.RecordAgentRun(parent, job, Unknown, "", "worker_pod_replaced")
		case job.Status != Accepted && time.Since(job.DispatchAt) > wire.RunTimeout+time.Minute:
			return s.store.RecordAgentRun(parent, job, Unknown, "", "worker_observation_unavailable")
		}
		return nil
	}
	var obs wire.Observation
	if job.Status == Accepted {
		version, bound, bindErr := s.store.BindAgentRun(ctx, job, target.PodUID())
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
		obs, err = target.Start(ctx, wire.Manifest{ConversationID: job.ConversationID, RunID: job.RunID,
			DefinitionID: version.DefinitionID, Revision: version.Revision, ContentID: version.ContentID,
			Model: version.Model, SystemInstructions: version.SystemInstructions, Tools: version.Tools, Input: job.Input})
		if errors.Is(err, ErrStartRejected) {
			return s.store.RecordAgentRun(parent, job, Failed, "", "worker_rejected_start")
		}
		if err != nil {
			return nil // Next pass queries this exact R and Pod. The only POST is above.
		}
	} else {
		obs, err = target.Observe(ctx, job.RunID)
		if err != nil {
			if time.Since(job.DispatchAt) > wire.RunTimeout+time.Minute {
				return s.store.RecordAgentRun(parent, job, Unknown, "", "worker_observation_unavailable")
			}
			return nil
		}
	}
	if obs.RunID != job.RunID || obs.PodUID != job.PodUID || obs.Revision != job.Revision || obs.ContentID != job.ContentID {
		if time.Since(job.DispatchAt) > wire.RunTimeout+time.Minute {
			return s.store.RecordAgentRun(parent, job, Unknown, "", "worker_observation_identity_mismatch")
		}
		return fmt.Errorf("worker observation differs from bound Run identity")
	}
	switch obs.Status {
	case wire.Starting, wire.Running:
		if time.Since(job.DispatchAt) > wire.RunTimeout+time.Minute {
			return s.store.RecordAgentRun(parent, job, Unknown, "", "worker_completion_unconfirmed")
		}
		if obs.Status == wire.Running && job.Status != Running {
			return s.store.RecordAgentRun(parent, job, Running, "", "")
		}
		return nil
	case wire.Succeeded:
		return s.store.RecordAgentRun(parent, job, Succeeded, obs.Report, "")
	case wire.Failed:
		return s.store.RecordAgentRun(parent, job, Failed, "", obs.Failure)
	case wire.Unknown:
		return s.store.RecordAgentRun(parent, job, Unknown, "", obs.Failure)
	default:
		if time.Since(job.DispatchAt) > wire.RunTimeout+time.Minute {
			return s.store.RecordAgentRun(parent, job, Unknown, "", "worker_observation_invalid")
		}
		return fmt.Errorf("invalid Worker observation state")
	}
}
