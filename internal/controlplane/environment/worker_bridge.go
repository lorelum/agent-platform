package environment

import (
	"context"
	"fmt"

	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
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
	VerifiedBridgePodUID(context.Context, WorkerSpec, ObjectRefs, string, func() string) (string, error)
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

func (c *Service) resolveBridge(id string, accepted ResidentCombination, storageLayoutVersion string) (*BridgeWorker, error) {
	if c.bridgeResolver == nil {
		if storageLayoutVersion == StorageLayoutV2 {
			return nil, fmt.Errorf("storage layout v2 requires Central Paseo (CONTROL_PLANE_PASEO_EXPOSURE_ENABLED): %w", apperr.ErrConflict)
		}
		return nil, accepted.ValidateBridgeMode(false)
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

// HealthyPaseoPodUID returns the current authenticated WorkerOps Pod, if any.
func (c *Service) HealthyPaseoPodUID(id string) string {
	return c.runtimePodUID(id)()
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
	if c.bridge == nil || ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	if err := c.bridge.ClearBridgeTarget(ctx, container.ID); err != nil {
		c.logger.Error("withdraw bridge Worker target", "container", container.ID, "err", err)
	}
}

// VerifiedBridgeWorker checks the observed fixed refs without reading the store
// or taking the lifecycle lock. The caller must recheck the observation before use.
func (c *Service) VerifiedBridgeWorker(ctx context.Context, before *Container, refs *K8sRefs, expectedPodUID string) (string, error) {
	if before.Status != StatusRunning || !refs.Complete || refs.Combination == nil || refs.Service == "" {
		return "", ErrInvalidSpec
	}
	if c.bridge == nil {
		return "", ErrOperatorUnavailable
	}
	if err := ValidateStorageLayoutVersion(refs.StorageLayoutVersion); err != nil {
		return "", err
	}
	bridge, err := c.resolveBridge(before.ID, *refs.Combination, refs.StorageLayoutVersion)
	if err != nil {
		return "", err
	}
	spec := WorkerSpec{
		ContainerID:   before.ID,
		Bridge:        bridge,
		Image:         ImageSpec(refs.Combination.Base),
		AgentImages:   make(map[string]ImageSpec, len(refs.Combination.Agents)),
		CustomEnabled: before.CustomEnabled,
	}
	for name, image := range refs.Combination.Agents {
		spec.AgentImages[name] = ImageSpec(image)
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return c.bridge.VerifiedBridgePodUID(ctx, spec, objectRefsFromStored(before.ID, c.namespace(), refs), expectedPodUID, c.runtimePodUID(before.ID))
}

// WorkerTerminalAvailable probes the terminal listener for an already verified Pod.
func (c *Service) WorkerTerminalAvailable(ctx context.Context, workerID, uid, dns string) bool {
	prober, ok := c.bridge.(interface {
		WorkerTerminalAvailable(context.Context, string, string, string) bool
	})
	return ok && prober.WorkerTerminalAvailable(ctx, workerID, uid, dns)
}

// WorkerSkillsAvailable probes Skills discovery for an already verified Pod.
func (c *Service) WorkerSkillsAvailable(ctx context.Context, uid, dns string) bool {
	prober, ok := c.bridge.(interface {
		WorkerSkillsAvailable(context.Context, string, string) bool
	})
	return ok && prober.WorkerSkillsAvailable(ctx, uid, dns)
}
