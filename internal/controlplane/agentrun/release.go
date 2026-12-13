package agentrun

import (
	"context"
	"errors"
	"fmt"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

var ErrUnclaimed = errors.New("worker Run was not claimed")

// FailureReleaseUnclaimed records a missing claim on the drained original Pod.
const FailureReleaseUnclaimed = "release_before_claim"

type releaseWorkers interface {
	Workers
	ReleasePod(context.Context, environment.Container) (string, error)
	ReleasedPodsExited(context.Context, environment.Container) (bool, error)
}

type drainTarget interface {
	Drain(context.Context) error
	ObserveEvents(context.Context, string, int64) (wire.Observation, error)
}

func (s *Service) ConfigureReleaseWorkers(workers releaseWorkers) { s.releases = workers }

func (s *Service) ReleasePod(ctx context.Context, worker environment.Container) string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	uid, err := s.releases.ReleasePod(ctx, worker)
	if err != nil {
		// The release transaction still captures the original binding. The scale
		// fallback requires proof that no owned Pod survived, not a successful probe.
		s.logger.Warn("read Worker Pod before release", "workerId", worker.ID, "err", err)
	}
	return uid
}

// DrainRelease returns whether an intent was handled and whether Scale 0 was
// accepted. An incomplete intent remains fenced for released reconciliation.
func (s *Service) DrainRelease(ctx context.Context, worker environment.Container, scale func(context.Context) error) (handled, scaled bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	uid, exists, err := s.store.RunRelease(ctx, worker.ID)
	if err != nil || !exists {
		return false, false, err
	}
	s.notifyConversation()
	if uid != "" {
		drainCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := s.drainPod(drainCtx, worker, uid)
		cancel()
		if err != nil && ctx.Err() == nil {
			s.logger.Warn("Worker drain receipt incomplete", "workerId", worker.ID, "err", err)
		}
	}
	if err := scale(ctx); err != nil {
		return true, false, err
	}
	jobs, err := s.store.DrainingRuns(ctx, worker.ID)
	if err != nil {
		return true, true, err
	}
	// Even with clean per-Run receipts, do not allow wake to reuse the old Pod.
	gone, err := s.releases.ReleasedPodsExited(ctx, worker)
	if err != nil {
		return true, true, err
	}
	if !gone {
		return true, true, fmt.Errorf("original Worker Pods have not exited: %w", apperr.ErrOperationBusy)
	}
	for _, job := range jobs {
		if err := s.store.RecordAgentRun(ctx, job, Unknown, "", "release"); err != nil {
			return true, true, err
		}
	}
	return true, true, s.store.FinishRunRelease(ctx, worker.ID)
}

func (s *Service) drainPod(ctx context.Context, worker environment.Container, uid string) error {
	target, err := s.releases.Target(ctx, Job{Run: Run{WorkerID: worker.ID}, Owner: worker.OwnerUserID, PodUID: uid})
	if err != nil {
		return err
	}
	drain, ok := target.(drainTarget)
	if !ok {
		return ErrUnavailable
	}
	if err := drain.Drain(ctx); err != nil {
		return err
	}
	jobs, err := s.store.DrainingRuns(ctx, worker.ID)
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if job.PodUID != uid {
			continue
		}
		for {
			obs, err := drain.ObserveEvents(ctx, job.RunID, job.WorkerCursor)
			if errors.Is(err, ErrUnclaimed) {
				if err := s.store.RecordAgentRun(ctx, job, Cancelled, "", FailureReleaseUnclaimed); err != nil {
					return err
				}
				break
			}
			if err != nil {
				return err
			}
			if Active(obs.Status) || obs.Status == wire.Starting {
				return fmt.Errorf("drained Run has no terminal observation: %w", ErrUnavailable)
			}
			if obs.Status == wire.Unknown && obs.Failure == "worker_supervisor_interrupted" {
				obs.Failure = "release"
			}
			committed, err := s.recordObservation(ctx, job, obs)
			if err != nil {
				return err
			}
			if !committed || !obs.MoreEvents {
				break
			}
			job.WorkerCursor = obs.EventCursor
		}
	}
	return nil
}
