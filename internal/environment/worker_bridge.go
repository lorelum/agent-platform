package environment

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lorelum/agent-platform/internal/apperr"
)

// BridgeWorker binds the resident to its WorkerOps endpoint on Central.
type BridgeWorker struct {
	WorkerURL           string
	WorkerHost          string
	WorkerTLSServerName string
}

// BridgeResolver supplies startup configuration for a resident.
type BridgeResolver func(containerID string, accepted ResidentCombination) (BridgeWorker, error)

type workerBridgeOperator interface {
	WaitBridgeReady(context.Context, WorkerSpec, ObjectRefs) error
	SyncBridgeTarget(context.Context, WorkerSpec, ObjectRefs, func() string) error
	VerifiedBridgePodUID(context.Context, WorkerSpec, ObjectRefs, func() string) (string, error)
	ClearBridgeTarget(context.Context, string) error
}

type healthyRuntimePod interface {
	HealthyPodUID(containerID string) string
}

// SetWorkerBridge wires startup-only configuration before lifecycle work begins.
func (c *Service) SetWorkerBridge(resolve BridgeResolver) error {
	if resolve == nil {
		return fmt.Errorf("bridge Host resolver required: %w", ErrInvalidSpec)
	}
	bridge, ok := c.operator.(workerBridgeOperator)
	if !ok {
		return ErrOperatorUnavailable
	}
	if _, ok := c.runtime.(healthyRuntimePod); !ok {
		return ErrRuntimeUnavailable
	}
	c.bridgeResolver, c.bridge = resolve, bridge
	return nil
}

func (c *Service) resolveBridge(id string, accepted ResidentCombination) (*BridgeWorker, error) {
	if c.bridgeResolver == nil {
		return nil, nil
	}
	bridge, err := c.bridgeResolver(id, accepted)
	if err != nil {
		return nil, fmt.Errorf("resolve bridge Worker: %w", err)
	}
	return &bridge, nil
}

func (c *Service) waitWorkerReady(ctx context.Context, spec WorkerSpec, refs ObjectRefs) error {
	if spec.Bridge == nil {
		return c.waiter.WaitReady(ctx, refs)
	}
	return c.bridge.WaitBridgeReady(ctx, spec, refs)
}

func (c *Service) runtimePodUID(id string) func() string {
	return func() string { return c.runtime.(healthyRuntimePod).HealthyPodUID(id) }
}

func (c *Service) syncWorkerBridge(ctx context.Context, spec WorkerSpec, refs ObjectRefs) {
	if spec.Bridge == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, reconcileOperationTimeout)
	defer cancel()
	if err := c.bridge.SyncBridgeTarget(ctx, spec, refs, c.runtimePodUID(spec.ContainerID)); err != nil {
		c.logger.Warn("bridge Worker target unavailable", "container", spec.ContainerID, "err", err)
	}
}

func (c *Service) clearBridgeOnError(ctx context.Context, container Container) {
	if c.bridge == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	if err := c.bridge.ClearBridgeTarget(ctx, container.ID); err != nil {
		c.logger.Error("withdraw bridge Worker target", "container", container.ID, "err", err)
	}
}

// VerifiedBridgeWorker reads the verified target Pod UID and desired revision.
// It does not pin the target against concurrent lifecycle changes.
func (c *Service) VerifiedBridgeWorker(ctx context.Context, id string) (podUID string, revision int64, err error) {
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return "", 0, err
	}
	var stored K8sRefs
	if container.Status != "running" || json.Unmarshal([]byte(container.K8sRefsJSON), &stored) != nil {
		return "", 0, fmt.Errorf("Worker has no valid running target: %w", apperr.ErrConflict)
	}
	if c.bridge == nil {
		return "", container.DesiredRevision, nil
	}
	if !stored.Complete || stored.Combination == nil {
		return "", 0, fmt.Errorf("bridge Worker has no complete running target: %w", apperr.ErrConflict)
	}
	bridge, err := c.resolveBridge(id, *stored.Combination)
	if err != nil {
		return "", 0, err
	}
	spec := WorkerSpec{ContainerID: id, Bridge: bridge, Image: ImageSpec(stored.Combination.Base), AgentImages: make(map[string]ImageSpec, len(stored.Combination.Agents))}
	for name, image := range stored.Combination.Agents {
		spec.AgentImages[name] = ImageSpec(image)
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	uid, err := c.bridge.VerifiedBridgePodUID(ctx, spec, refsFromStoredOrID(container, c.namespace()), c.runtimePodUID(id))
	if err != nil {
		return "", 0, err
	}
	return uid, container.DesiredRevision, nil
}
