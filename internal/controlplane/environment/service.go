package environment

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/support/audit"
)

// Store persists only lifecycle facts used by this owner.
type Store interface {
	GetContainer(context.Context, string) (Container, error)
	ListContainers(context.Context) ([]Container, error)
	SettleWorkerContent(context.Context, string) error
	SetContainerStatus(context.Context, string, string) error
	SetContainerFailure(context.Context, string, string) error
	ConditionalRecover(context.Context, string) (bool, error)
	ConditionalRelease(context.Context, string, ...string) (bool, error)
	ConditionalDisableRelease(context.Context, string, ...string) (bool, error)
	ConditionalWake(context.Context, string) (bool, error)
	RetryFailedContainer(context.Context, string) (bool, error)
	DeleteContainer(context.Context, string) error
	SetK8sRefs(context.Context, string, K8sRefs) error
	AppendAuditLog(context.Context, *audit.AuditLog) error
	SetDesiredConfigIfRevision(context.Context, string, int64, DesiredConfig) (int64, error)
}

type AdoptStore interface {
	GetContainer(context.Context, string) (Container, error)
	RegisterEnvironment(context.Context, *Container) error
}

// ProjectionProvider supplies already accepted content and shared references.
// Preparation failures never fall back to empty native configuration.
type ProjectionProvider interface {
	PrepareProjection(context.Context, Container, map[string]ResidentImage) (ConfigProjection, *OMPProjection, string, error)
}

func (c *Service) SetProjectionProvider(p ProjectionProvider)   { c.projection = p }
func (c *Service) SetPostReady(f func(context.Context, string)) { c.postReady = f }
func (c *Service) Lock(id string) func()                        { return c.ops.lock(id) }
func (c *Service) ConnectionPassword(ctx context.Context, id string) (string, error) {
	reader, ok := c.operator.(interface {
		ReadPaseoPassword(context.Context, string) (string, error)
	})
	if !ok {
		return "", ErrOperatorUnavailable
	}
	if _, err := c.store.GetContainer(ctx, id); err != nil {
		return "", err
	}
	return reader.ReadPaseoPassword(ctx, id)
}
func (c *Service) Get(ctx context.Context, id string) (Container, error) {
	return c.store.GetContainer(ctx, id)
}
func (c *Service) OperatorAvailable() bool            { return c.operator != nil }
func (c *Service) Available() bool                    { return c.operator != nil && c.waiter != nil }
func (c *Service) StartProvision(container Container) { go c.provision(container) }

type wakeInbox struct {
	ctx     context.Context
	ready   chan struct{}
	pending map[string]struct{}
}

// Only a running reconciler has an inbox. Without one, the next startup
// cycle recovers creating rows from the store.
var wakeInboxes = struct {
	sync.Mutex
	active map[*Service]*wakeInbox
}{active: make(map[*Service]*wakeInbox)}

func (c *Service) openWakeInbox(ctx context.Context) (*wakeInbox, error) {
	wakeInboxes.Lock()
	defer wakeInboxes.Unlock()
	if wakeInboxes.active[c] != nil {
		return nil, fmt.Errorf("%w: lifecycle reconciler already running", apperr.ErrConflict)
	}
	inbox := &wakeInbox{ctx: ctx, ready: make(chan struct{}, 1)}
	wakeInboxes.active[c] = inbox
	return inbox, nil
}

func (c *Service) closeWakeInbox() {
	wakeInboxes.Lock()
	defer wakeInboxes.Unlock()
	delete(wakeInboxes.active, c)
}

func (c *Service) notifyWake(id string) {
	wakeInboxes.Lock()
	defer wakeInboxes.Unlock()
	inbox := wakeInboxes.active[c]
	if inbox == nil || inbox.ctx.Err() != nil {
		return
	}
	if len(inbox.pending) == 0 {
		inbox.pending = make(map[string]struct{})
		inbox.ready <- struct{}{}
	}
	inbox.pending[id] = struct{}{}
}

func (inbox *wakeInbox) take() map[string]struct{} {
	wakeInboxes.Lock()
	defer wakeInboxes.Unlock()
	batch := inbox.pending
	inbox.pending = nil
	return batch
}

type PaseoWorkerState struct {
	State                      string `json:"state"`
	PodUID                     string `json:"podUid,omitempty"`
	Revision                   uint64 `json:"revision"`
	AgentConversationsRevision int64  `json:"agentConversationsRevision,omitempty"`
}

type paseoRuntimeState interface {
	PodChanges() <-chan struct{}
	PaseoPodState(id string) (uid string, connected bool)
}

func (c *Service) PaseoStateChanges() (lifecycle, pods <-chan struct{}) {
	c.paseoStateMu.Lock()
	if c.paseoStateChange == nil {
		c.paseoStateChange = make(chan struct{})
	}
	lifecycle = c.paseoStateChange
	c.paseoStateMu.Unlock()
	if r, ok := c.runtime.(paseoRuntimeState); ok {
		pods = r.PodChanges()
	}
	return lifecycle, pods
}

func (c *Service) SetWorkerReleaseNotifier(fn func(workerID string)) {
	c.paseoStateMu.Lock()
	c.onWorkerReleased = fn
	c.paseoStateMu.Unlock()
}

func (c *Service) notifyWorkerReleased(workerID string) {
	c.paseoStateMu.Lock()
	fn := c.onWorkerReleased
	c.paseoStateMu.Unlock()
	if fn != nil {
		fn(workerID)
	}
}

func (c *Service) notifyPaseoStateChange() {
	c.paseoStateMu.Lock()
	defer c.paseoStateMu.Unlock()
	if c.paseoStateChange != nil {
		close(c.paseoStateChange)
		c.paseoStateChange = make(chan struct{})
	}
}

func (c *Service) PaseoWorkerStates(ctx context.Context) (map[string]PaseoWorkerState, error) {
	workers, err := c.store.ListContainers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list Paseo Worker states: %w", err)
	}
	runtime, _ := c.runtime.(paseoRuntimeState)
	states := make(map[string]PaseoWorkerState, len(workers))
	for _, worker := range workers {
		state := PaseoWorkerState{State: "unknown"}
		switch {
		case worker.Status == StatusReleased:
			state.State = "released"
		case worker.Status == StatusRunning && runtime != nil:
			uid, connected := runtime.PaseoPodState(worker.ID)
			if uid != "" {
				state.State, state.PodUID = "unreachable", uid
				if connected {
					state.State = "connected"
				}
			}
		}
		state.Revision = worker.PaseoRevision
		states[worker.ID] = state
	}
	return states, nil
}
func (c *Service) ResolveAgents(agents []string, framework string) ([]string, string, error) {
	return resolveResidentAgents(agents, framework)
}

// WaitLock tolerates a normal reconcile without admitting work after a request
// cancellation. Long resource operations still return an actionable rejection.
func (c *Service) WaitLock(ctx context.Context, id string) (func(), error) {
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	unlock, err := c.ops.wait(waitCtx, id)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("waiting for worker operation: %w", apperr.ErrOperationBusy)
	}
	return unlock, nil
}
func (c *Service) ready(ctx context.Context, id string) {
	if c.postReady != nil {
		c.postReady(ctx, id)
	}
}
func (c *Service) prepareProjection(ctx context.Context, container Container, agents map[string]ResidentImage) (ConfigProjection, *OMPProjection, string, error) {
	if c.projection == nil {
		return ConfigProjection{}, nil, "", fmt.Errorf("accepted configuration projection unavailable: %w", apperr.ErrConflict)
	}
	return c.projection.PrepareProjection(ctx, container, agents)
}

// Reconcile and ReconcileConfig require the existing operation lock from callers.
func (c *Service) Reconcile(ctx context.Context, container Container) error {
	if c.operator == nil {
		return ErrOperatorUnavailable
	}
	if container.Status == StatusReleased {
		if _, _, err := c.drainRunRelease(ctx, container); err != nil {
			return err
		}
	}
	spec, err := c.workerSpec(ctx, container)
	if err != nil {
		return err
	}
	_, err = c.operator.Reconcile(ctx, spec)
	return err
}
func (c *Service) ReconcileConfig(ctx context.Context, container Container, modelsChanged bool) (ConfigProjection, error) {
	if c.operator == nil {
		return ConfigProjection{}, ErrOperatorUnavailable
	}
	spec, err := c.workerSpec(ctx, container)
	if err != nil {
		return ConfigProjection{}, err
	}
	opCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	spec.OMPModelsChanged = modelsChanged
	_, err = c.operator.ReconcileConfig(opCtx, spec)
	return spec.Config, err
}

func (c *Service) UpdateConfig(ctx context.Context, id string, expected int64, raw DesiredConfig) (int64, error) {
	config, err := ParseDesiredConfig(raw)
	if err != nil {
		return 0, err
	}
	return c.store.SetDesiredConfigIfRevision(ctx, id, expected, config)
}
