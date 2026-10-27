package resident

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lorelum/agent-platform/internal/agents/omp"
	"github.com/lorelum/agent-platform/internal/ompconfig"
	"github.com/lorelum/agent-platform/internal/storage"
)

// acceptResidentTarget preserves the instance's saved agent set. An explicit
// ompConfigId adopts OMP for a Codex-only instance and fixes exact models.yml
// content; omitting it keeps the current snapshot. There is no removal or
// arbitrary switching API. A failed DB commit restores the previous Secret.
func (c *Creator) acceptResidentTarget(ctx context.Context, id, key string, revision int64, maintenance bool, ompConfigID string) (storage.Container, bool, error) {
	ompConfigID = strings.TrimSpace(ompConfigID)
	if accepted, replay, err := c.store.ReplayResidentUpdate(ctx, id, key, revision, maintenance, ompConfigID); err != nil || replay {
		return accepted, replay, err
	}
	container, err := c.store.GetContainer(ctx, id)
	if err != nil {
		return storage.Container{}, false, err
	}
	var refs storage.K8sRefs
	if container.K8sRefsJSON != "" {
		if err := json.Unmarshal([]byte(container.K8sRefsJSON), &refs); err != nil {
			return storage.Container{}, false, fmt.Errorf("resident facts missing: %w", storage.ErrConflict)
		}
	}
	currentOMP := refs.Combination != nil && containsAgent(mapKeys(refs.Combination.Agents), omp.Framework)
	willHaveOMP := currentOMP || ompConfigID != ""
	if willHaveOMP && ompConfigID == "" {
		// Keeping the accepted snapshot requires its instance Secret to still be
		// the exact accepted bytes; a missing or edited Secret fails closed.
		applied, found, err := c.store.GetAppliedOMPConfig(ctx, id)
		if err != nil {
			return storage.Container{}, false, err
		}
		if !found {
			return storage.Container{}, false, fmt.Errorf("target includes OMP but no applied configuration; select ompConfigId: %w", storage.ErrInvalid)
		}
		if c.omp == nil {
			return storage.Container{}, false, ompconfig.ErrSecretsUnavailable
		}
		exact, err := c.omp.ReadInstanceModels(ctx, id)
		if err != nil {
			return storage.Container{}, false, err
		}
		if storage.HashOMPContent(exact) != applied.ModelsSHA256 {
			return storage.Container{}, false, fmt.Errorf("%w: applied models Secret differs from the fixed snapshot", omp.ErrSecretConflict)
		}
	}
	var appliedInput *storage.AppliedOMPInput
	var previousSecret []byte
	previousExists := false
	secretWritten := false
	if ompConfigID != "" {
		if c.omp == nil {
			return storage.Container{}, false, ompconfig.ErrSecretsUnavailable
		}
		snapshot, err := c.omp.Resolve(ctx, ompConfigID)
		if err != nil {
			return storage.Container{}, false, err
		}
		appliedInput = appliedInputOf(snapshot)
		previousSecret, err = c.omp.ReadInstanceModels(ctx, id)
		if err == nil {
			previousExists = true
		} else if !errors.Is(err, omp.ErrSecretMissing) {
			return storage.Container{}, false, err
		}
		if err := c.omp.WriteInstanceModels(ctx, id, snapshot.RealModelsYAML); err != nil {
			return storage.Container{}, false, err
		}
		secretWritten = true
	}
	restore := func() error {
		if !secretWritten {
			return nil
		}
		return c.restoreOMPModels(ctx, id, previousSecret, previousExists)
	}
	accepted, replay, err := c.store.AcceptResidentUpdate(ctx, id, key, revision, maintenance, appliedInput)
	if err != nil {
		err = errors.Join(err, restore())
		return storage.Container{}, replay, err
	}
	c.audit("container.runtime-update.accepted", "container:"+id, map[string]any{"maintenance": maintenance, "replay": replay, "revision": accepted.DesiredRevision, "ompConfigId": ompConfigID})
	return accepted, replay, nil
}

func (c *Creator) restoreOMPModels(ctx context.Context, id string, previous []byte, exists bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	var err error
	if exists {
		err = c.omp.WriteInstanceModels(ctx, id, previous)
	} else {
		err = c.omp.DeleteInstanceModels(ctx, id)
	}
	if err != nil {
		return fmt.Errorf("restore accepted OMP models Secret: %w", err)
	}
	return nil
}

// ApplyOMPConfig applies one accepted configuration snapshot to an existing
// running Pod. With configID it first fixes new content and credentials; without
// it the last applied snapshot is re-applied and its Secret hash is verified.
// The cluster chain runs asynchronously and only ever preserves the Pod.
func (c *Creator) ApplyOMPConfig(ctx context.Context, containerID, configID string) (storage.AppliedOMPConfig, error) {
	return c.ApplyOMPConfigWithOperation(ctx, containerID, configID, "")
}

// ApplyOMPConfigWithOperation 与 ApplyOMPConfig 相同，但把调用方生成的
// operationId 写入本条应用的受理与终态审计，供状态端点精确关联；空值保持
// 历史行为（仅按容器取最近窗口）。
func (c *Creator) ApplyOMPConfigWithOperation(ctx context.Context, containerID, configID, operationID string) (storage.AppliedOMPConfig, error) {
	unlock := c.ops.lock(containerID)
	defer unlock()
	container, err := c.store.GetContainer(ctx, containerID)
	if err != nil {
		return storage.AppliedOMPConfig{}, err
	}
	if container.Status != "running" {
		return storage.AppliedOMPConfig{}, fmt.Errorf("%w: container status %q, apply requires running", ErrInvalidState, container.Status)
	}
	var refs storage.K8sRefs
	if err := json.Unmarshal([]byte(container.K8sRefsJSON), &refs); err != nil || refs.Combination == nil {
		return storage.AppliedOMPConfig{}, fmt.Errorf("%w: fixed combination required", storage.ErrConflict)
	}
	if _, selected := refs.Combination.Agents[omp.Framework]; !selected {
		return storage.AppliedOMPConfig{}, fmt.Errorf("%w: target does not include OMP", storage.ErrInvalid)
	}
	var applied storage.AppliedOMPConfig
	if configID != "" {
		if c.omp == nil {
			return storage.AppliedOMPConfig{}, ompconfig.ErrSecretsUnavailable
		}
		snapshot, err := c.omp.Resolve(ctx, configID)
		if err != nil {
			return storage.AppliedOMPConfig{}, err
		}
		previousSecret, readErr := c.omp.ReadInstanceModels(ctx, containerID)
		previousExists := readErr == nil
		if readErr != nil && !errors.Is(readErr, omp.ErrSecretMissing) {
			return storage.AppliedOMPConfig{}, readErr
		}
		if err := c.omp.WriteInstanceModels(ctx, containerID, snapshot.RealModelsYAML); err != nil {
			return storage.AppliedOMPConfig{}, err
		}
		if err := c.store.SetAppliedOMPConfig(ctx, containerID, appliedInputOf(snapshot)); err != nil {
			err = errors.Join(err, c.restoreOMPModels(ctx, containerID, previousSecret, previousExists))
			return storage.AppliedOMPConfig{}, err
		}
		applied = storage.AppliedOMPConfig{
			ContainerID: containerID, ConfigID: snapshot.ConfigID, Version: snapshot.Version,
			ConfigYAML: snapshot.ConfigYAML, ModelsYAML: snapshot.ModelsYAML,
			ConfigSHA256: snapshot.ConfigSHA256, ModelsSHA256: snapshot.ModelsSHA256,
		}
	} else {
		current, found, err := c.store.GetAppliedOMPConfig(ctx, containerID)
		if err != nil {
			return storage.AppliedOMPConfig{}, err
		}
		if !found {
			return storage.AppliedOMPConfig{}, fmt.Errorf("%w: no applied OMP configuration; select ompConfigId", ErrInvalidState)
		}
		if c.omp == nil {
			return storage.AppliedOMPConfig{}, ompconfig.ErrSecretsUnavailable
		}
		exact, err := c.omp.ReadInstanceModels(ctx, containerID)
		if err != nil {
			return storage.AppliedOMPConfig{}, err
		}
		if storage.HashOMPContent(exact) != current.ModelsSHA256 {
			return storage.AppliedOMPConfig{}, fmt.Errorf("%w: applied models Secret differs from the fixed snapshot", omp.ErrSecretConflict)
		}
		applied = current
	}
	c.audit("container.omp.accepted", "container:"+containerID, map[string]any{
		"ompConfigId": applied.ConfigID, "version": applied.Version,
		"configSHA256": applied.ConfigSHA256, "modelsSHA256": applied.ModelsSHA256,
		"operationId": operationID,
	})
	go c.applyOMPChain(containerID, applied, operationID)
	return applied, nil
}

// applyOMPChain delivers files, confirms provider directories and reloads only
// targeted native sessions inside the existing Pod. Failures and unknown results
// preserve the Pod and are reported as evidence.
func (c *Creator) applyOMPChain(containerID string, accepted storage.AppliedOMPConfig, operationID string) {
	unlock := c.ops.lock(containerID)
	defer unlock()
	ctx := context.Background()
	container, err := c.store.GetContainer(ctx, containerID)
	if err != nil {
		c.logger.Error("omp apply container lookup failed", "container", containerID, "err", err)
		return
	}
	if container.Status != "running" {
		c.audit("container.omp.failed", "container:"+containerID, map[string]any{"ompConfigId": accepted.ConfigID, "version": accepted.Version, "operationId": operationID, "err": "容器状态已变化", "unknown": true})
		return
	}
	current, found, err := c.store.GetAppliedOMPConfig(ctx, containerID)
	if err != nil || !found || current.ModelsSHA256 != accepted.ModelsSHA256 || current.ConfigSHA256 != accepted.ConfigSHA256 {
		// A newer explicit apply/update superseded this chain.
		return
	}
	spec, err := c.workerSpec(ctx, container)
	if err != nil {
		c.audit("container.omp.failed", "container:"+containerID, map[string]any{"ompConfigId": accepted.ConfigID, "version": accepted.Version, "operationId": operationID, "err": err.Error(), "unknown": false})
		return
	}
	opCtx, cancel := context.WithTimeout(ctx, activateOpTimeout)
	_, err = c.operator.ReconcileConfig(opCtx, spec)
	cancel()
	if err != nil {
		c.audit("container.omp.failed", "container:"+containerID, map[string]any{"ompConfigId": accepted.ConfigID, "version": accepted.Version, "operationId": operationID, "err": "reconcile omp files: " + err.Error(), "unknown": false})
		return
	}
	if c.ompReloader == nil {
		c.audit("container.omp.failed", "container:"+containerID, map[string]any{"ompConfigId": accepted.ConfigID, "version": accepted.Version, "operationId": operationID, "err": "omp files delivered; activation unavailable; Pod preserved", "unknown": true})
		return
	}
	reloadCtx, reloadCancel := context.WithTimeout(ctx, reloadTimeout)
	result, err := c.ompReloader.ReloadConfig(reloadCtx, containerID, accepted.ConfigSHA256, accepted.ModelsSHA256)
	reloadCancel()
	if err != nil {
		c.logger.Error("omp activation failed", "container", containerID, "config", accepted.ConfigID, "err", err)
		c.audit("container.omp.failed", "container:"+containerID, map[string]any{"ompConfigId": accepted.ConfigID, "version": accepted.Version, "operationId": operationID, "err": fmt.Errorf("%w; Pod preserved: %w", omp.ErrActivationUnknown, err).Error(), "unknown": true})
		return
	}
	c.audit("container.omp.activated", "container:"+containerID, map[string]any{"ompConfigId": accepted.ConfigID, "version": accepted.Version, "operationId": operationID, "result": result})
}

func mapKeys(values map[string]storage.ResidentImage) []string {
	out := make([]string, 0, len(values))
	for name := range values {
		out = append(out, name)
	}
	return out
}
