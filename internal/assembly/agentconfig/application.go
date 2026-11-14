package agentconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/omp"
)

type Application struct {
	store       RuntimeStore
	omp         *Service
	environment Environment
	reloader    CatalogReloader
	ompReloader OMPConfigReloader
}

func NewApplication(store RuntimeStore, profiles *Service, runtime Environment, catalog CatalogReloader, omp OMPConfigReloader) *Application {
	return &Application{store: store, omp: profiles, environment: runtime, reloader: catalog, ompReloader: omp}
}

func (c *Application) RestoreOMPModels(ctx context.Context, id string, previous []byte, exists bool) error {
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
func (c *Application) ApplyOMPConfig(ctx context.Context, containerID, configID, operationID string) (AppliedOMPConfig, error) {
	unlock := c.environment.Lock(containerID)
	defer unlock()
	container, err := c.store.GetContainer(ctx, containerID)
	if err != nil {
		return AppliedOMPConfig{}, err
	}
	if container.Status != "running" {
		return AppliedOMPConfig{}, fmt.Errorf("%w: container status %q, apply requires running", environment.ErrInvalidState, container.Status)
	}
	var refs environment.K8sRefs
	if err := json.Unmarshal([]byte(container.K8sRefsJSON), &refs); err != nil || refs.Combination == nil {
		return AppliedOMPConfig{}, fmt.Errorf("%w: fixed combination required", apperr.ErrConflict)
	}
	if _, selected := refs.Combination.Agents[omp.Framework]; !selected {
		return AppliedOMPConfig{}, fmt.Errorf("%w: target does not include OMP", apperr.ErrInvalid)
	}
	var applied AppliedOMPConfig
	if configID != "" {
		if c.omp == nil {
			return AppliedOMPConfig{}, ErrSecretsUnavailable
		}
		snapshot, err := c.omp.Resolve(ctx, configID)
		if err != nil {
			return AppliedOMPConfig{}, err
		}
		previousSecret, readErr := c.omp.ReadInstanceModels(ctx, containerID)
		previousExists := readErr == nil
		if readErr != nil && !errors.Is(readErr, omp.ErrSecretMissing) {
			return AppliedOMPConfig{}, readErr
		}
		if err := c.omp.WriteInstanceModels(ctx, containerID, snapshot.RealModelsYAML); err != nil {
			return AppliedOMPConfig{}, err
		}
		if err := c.store.SetAppliedOMPConfig(ctx, containerID, appliedInputOf(snapshot)); err != nil {
			err = errors.Join(err, c.RestoreOMPModels(ctx, containerID, previousSecret, previousExists))
			return AppliedOMPConfig{}, err
		}
		applied = AppliedOMPConfig{
			ContainerID: containerID, ConfigID: snapshot.ConfigID, Version: snapshot.Version,
			ConfigYAML: snapshot.ConfigYAML, ModelsYAML: snapshot.ModelsYAML,
			ConfigSHA256: snapshot.ConfigSHA256, ModelsSHA256: snapshot.ModelsSHA256,
		}
	} else {
		current, found, err := c.store.GetAppliedOMPConfig(ctx, containerID)
		if err != nil {
			return AppliedOMPConfig{}, err
		}
		if !found {
			return AppliedOMPConfig{}, fmt.Errorf("%w: no applied OMP configuration; select ompConfigId", environment.ErrInvalidState)
		}
		if c.omp == nil {
			return AppliedOMPConfig{}, ErrSecretsUnavailable
		}
		exact, err := c.omp.ReadInstanceModels(ctx, containerID)
		if err != nil {
			return AppliedOMPConfig{}, err
		}
		if HashOMPContent(exact) != current.ModelsSHA256 {
			return AppliedOMPConfig{}, fmt.Errorf("%w: applied models Secret differs from the fixed snapshot", omp.ErrSecretConflict)
		}
		applied = current
	}
	c.environment.AuditFor(ctx, "container.omp.accepted", "container:"+containerID, map[string]any{
		"ompConfigId": applied.ConfigID, "version": applied.Version,
		"configSHA256": applied.ConfigSHA256, "modelsSHA256": applied.ModelsSHA256,
		"operationId": operationID,
	})
	go c.applyOMPChain(context.WithoutCancel(ctx), containerID, applied, operationID)
	return applied, nil
}

// applyOMPChain delivers files, confirms provider directories and reloads only
// targeted native sessions inside the existing Pod. Failures and unknown results
// preserve the Pod and are reported as evidence.
func (c *Application) applyOMPChain(ctx context.Context, containerID string, accepted AppliedOMPConfig, operationID string) {
	unlock := c.environment.Lock(containerID)
	defer unlock()
	container, err := c.store.GetContainer(ctx, containerID)
	if err != nil {
		slog.Error("omp apply container lookup failed", "container", containerID, "err", err)
		return
	}
	if container.Status != "running" {
		c.environment.AuditFor(ctx, "container.omp.failed", "container:"+containerID, map[string]any{"ompConfigId": accepted.ConfigID, "version": accepted.Version, "operationId": operationID, "err": "容器状态已变化", "unknown": true})
		return
	}
	current, found, err := c.store.GetAppliedOMPConfig(ctx, containerID)
	if err != nil || !found || current.ModelsSHA256 != accepted.ModelsSHA256 || current.ConfigSHA256 != accepted.ConfigSHA256 {
		// A newer explicit apply/update superseded this chain.
		return
	}
	opCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	_, err = c.environment.ReconcileConfig(opCtx, container)
	cancel()
	if err != nil {
		c.environment.AuditFor(ctx, "container.omp.failed", "container:"+containerID, map[string]any{"ompConfigId": accepted.ConfigID, "version": accepted.Version, "operationId": operationID, "err": "reconcile omp files: " + err.Error(), "unknown": false})
		return
	}
	if c.ompReloader == nil {
		c.environment.AuditFor(ctx, "container.omp.failed", "container:"+containerID, map[string]any{"ompConfigId": accepted.ConfigID, "version": accepted.Version, "operationId": operationID, "err": "omp files delivered; activation unavailable; Pod preserved", "unknown": true})
		return
	}
	reloadCtx, reloadCancel := context.WithTimeout(ctx, 260*time.Second)
	result, err := c.ompReloader.ReloadConfig(reloadCtx, containerID, accepted.ConfigSHA256, accepted.ModelsSHA256)
	reloadCancel()
	if err != nil {
		slog.Error("omp activation failed", "container", containerID, "config", accepted.ConfigID, "err", err)
		c.environment.AuditFor(ctx, "container.omp.failed", "container:"+containerID, map[string]any{"ompConfigId": accepted.ConfigID, "version": accepted.Version, "operationId": operationID, "err": fmt.Errorf("%w; Pod preserved: %w", omp.ErrActivationUnknown, err).Error(), "unknown": true})
		return
	}
	c.environment.AuditFor(ctx, "container.omp.activated", "container:"+containerID, map[string]any{"ompConfigId": accepted.ConfigID, "version": accepted.Version, "operationId": operationID, "result": result})
}

func appliedInputOf(snapshot Snapshot) *AppliedOMPInput {
	return &AppliedOMPInput{ConfigID: snapshot.ConfigID, Version: snapshot.Version, ConfigYAML: snapshot.ConfigYAML, ModelsYAML: snapshot.ModelsYAML, ConfigSHA256: snapshot.ConfigSHA256, ModelsSHA256: snapshot.ModelsSHA256}
}

func (c *Application) VerifyAcceptedModels(ctx context.Context, id, expectedHash string) error {
	if c.omp == nil {
		return ErrSecretsUnavailable
	}
	exact, err := c.omp.ReadInstanceModels(ctx, id)
	if err != nil {
		return err
	}
	if HashOMPContent(exact) != expectedHash {
		return fmt.Errorf("%w: applied models Secret differs from the fixed snapshot", omp.ErrSecretConflict)
	}
	return nil
}

// PrepareInstance fixes the exact profile bytes before DB acceptance. The
// caller restores only if acceptance fails; accepted snapshots are never replayed.
func (c *Application) PrepareInstance(ctx context.Context, id, profileID string) (*AppliedOMPInput, func() error, error) {
	if c.omp == nil {
		return nil, nil, ErrSecretsUnavailable
	}
	snapshot, err := c.omp.Resolve(ctx, profileID)
	if err != nil {
		return nil, nil, err
	}
	previous, readErr := c.omp.ReadInstanceModels(ctx, id)
	exists := readErr == nil
	if readErr != nil && !errors.Is(readErr, omp.ErrSecretMissing) {
		return nil, nil, readErr
	}
	if err := c.omp.WriteInstanceModels(ctx, id, snapshot.RealModelsYAML); err != nil {
		return nil, nil, err
	}
	return appliedInputOf(snapshot), func() error { return c.RestoreOMPModels(ctx, id, previous, exists) }, nil
}

// OMPProjection reads the accepted instance snapshot, never the mutable profile.
func (c *Application) OMPProjection(ctx context.Context, id string) (*environment.OMPProjection, error) {
	applied, found, err := c.store.GetAppliedOMPConfig(ctx, id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w: target includes OMP but no applied configuration snapshot exists", apperr.ErrConflict)
	}
	return &environment.OMPProjection{ConfigYAML: applied.ConfigYAML, ConfigSHA256: applied.ConfigSHA256, ModelsSHA256: applied.ModelsSHA256}, nil
}
