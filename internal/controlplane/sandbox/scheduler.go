package sandbox

import (
	"context"
	"sort"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

func (s *Service) nudge() {
	select {
	case s.nudgeCh <- struct{}{}:
	default:
	}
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
		a, b := s.lastChecked[refs[i].ID], s.lastChecked[refs[j].ID]
		if a.Equal(b) {
			return !refs[i].UnknownRegistration && refs[j].UnknownRegistration
		}
		return a.Before(b)
	})
	s.mu.Unlock()

	for _, ref := range refs {
		if ctx.Err() != nil {
			return
		}
		var interval time.Duration
		if ref.UnresolvedSince != "" || (ref.PhysicalCleaned && ref.UnknownRegistration) {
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
			// A backlog of offline revocations must not occupy physical cleanup slots.
			sem := s.cleanupSem
			if ref.PhysicalCleaned {
				sem = s.revokeSem
			}
			s.tryDispatch(ctx, ref.ID, sem)
		} else {
			s.tryDispatch(ctx, ref.ID, s.provisionSem)
		}
	}
}

func (s *Service) tryDispatch(ctx context.Context, id string, sem chan struct{}) {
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
		var shouldNudge bool
		if sem == s.provisionSem {
			shouldNudge = s.reconcileActive(ctx, id)
			<-sem
		} else {
			shouldNudge = s.reconcileTerminating(ctx, id, sem)
		}
		s.mu.Lock()
		delete(s.inFlight, id)
		if shouldNudge && sem == s.cleanupSem {
			// The first revocation after physical cleanup is not a retry.
			delete(s.lastChecked, id)
		} else {
			s.lastChecked[id] = s.now()
		}
		s.mu.Unlock()
		if shouldNudge && ctx.Err() == nil {
			s.nudge()
		}
	}()
}
