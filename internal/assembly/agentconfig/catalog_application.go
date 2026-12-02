package agentconfig

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/codex"
)

// ActivateCatalogProfile asynchronously applies the desired Codex catalog in this Pod.
// File delivery, directory confirmation and native reload are separate evidence.
// Failures preserve the Pod; explicit rebuild remains a separate operation.
func (c *Application) ActivateCatalogProfile(ctx context.Context, containerID, profileID, operationID string) error {
	if c.store == nil {
		return errors.New("lifecycle: nil storage")
	}
	if !c.environment.OperatorAvailable() {
		return environment.ErrOperatorUnavailable
	}
	container, err := c.store.GetContainer(ctx, containerID)
	if err != nil {
		return err
	}
	if container.Status != "running" {
		return fmt.Errorf("%w: 容器状态 %q，仅 running 可激活 catalog profile", apperr.ErrConflict, container.Status)
	}
	profile, err := c.store.GetCatalogProfile(ctx, profileID)
	if err != nil {
		return err
	}
	if err := ValidateCatalogBinding(container.Framework, profile); err != nil {
		return err
	}
	snapshot, err := AcceptCatalogData(profile.DataJSON)
	if err != nil {
		return err
	}
	c.environment.AuditFor(ctx, "container.catalog.accepted", "container:"+containerID, map[string]any{"profile": profileID, "operationId": operationID})
	ctx = context.WithoutCancel(ctx)
	go func() {
		// 后台链不受请求生命周期约束；容器锁把链与 provision/reconcile 串行。
		if err := c.activateCatalogProfileChain(ctx, containerID, profileID, snapshot, operationID); err != nil {
			slog.Error("catalog activation failed", "container", containerID, "profile", profileID, "err", err)
			c.environment.AuditFor(ctx, "container.catalog.failed", "container:"+containerID, map[string]any{"profile": profileID, "operationId": operationID, "err": err.Error(), "unknown": errors.Is(err, codex.ErrActivationUnknown)})
		}
	}()
	return nil
}

func (c *Application) activateCatalogProfileChain(ctx context.Context, containerID, profileID, snapshot, operationID string) error {
	unlock := c.environment.Lock(containerID)
	defer unlock()
	container, err := c.store.GetContainer(ctx, containerID)
	if err != nil {
		return err
	}
	// 锁内重验：受理与持锁之间容器可能已被 release/置 failed。
	if container.Status != "running" {
		return fmt.Errorf("%w: 容器状态 %q（受理后变化）", apperr.ErrConflict, container.Status)
	}

	if c.central != nil {
		if c.central.resolve == nil {
			return fmt.Errorf("Central catalog resolver unavailable: %w", apperr.ErrConflict)
		}
		// Use one budget across DB, ConfigMap, projection and native RPC.
		opCtx, cancel := context.WithTimeout(ctx, 260*time.Second)
		defer cancel()
		target, bound, err := c.central.resolve(opCtx, containerID)
		if err != nil {
			return fmt.Errorf("Central catalog target unavailable: %w", apperr.ErrConflict)
		}
		if bound {
			if target.ServerID == "" || target.PodUID == "" || target.RuntimeInstanceID == "" ||
				target.Revision != container.DesiredRevision || c.central.verify == nil || c.central.client == nil {
				return fmt.Errorf("Central catalog target not confirmed ready: %w", apperr.ErrConflict)
			}
			current := func(ctx context.Context) bool {
				if ctx.Err() != nil {
					return false
				}
				observed, bound, err := c.central.resolve(ctx, containerID)
				return err == nil && bound && observed == target && ctx.Err() == nil
			}
			return c.applyCatalogProfile(opCtx, container, profileID, snapshot, operationID, target.ServerID, current)
		}
	}
	return c.applyCatalogProfile(ctx, container, profileID, snapshot, operationID, "", nil)
}

func (c *Application) applyCatalogProfile(ctx context.Context, container environment.Container, profileID, snapshot, operationID, serverID string, current func(context.Context) bool) error {
	containerID := container.ID
	// 顺序硬约束（#111）：先写 DB 期望态，再 patch CM——60s 周期 reconcile 以
	// DB 期望态对拍 CM，顺序颠倒会把刚 patch 的 CM 当 drift 修回（仓库已三起）。
	if err := c.store.SetContainerCatalogProfile(ctx, containerID, profileID, snapshot); err != nil {
		return err
	}
	container.CatalogProfileID = profileID
	container.CatalogSnapshotJSON = snapshot
	if current != nil && !current(ctx) {
		return fmt.Errorf("%w: Central target changed before ConfigMap delivery", codex.ErrActivationUnknown)
	}
	opCtx, opCancel := context.WithTimeout(ctx, 30*time.Second)
	projection, err := c.environment.ReconcileConfig(opCtx, container)
	opCancel()
	if current != nil && !current(ctx) {
		return fmt.Errorf("%w: Central target changed during ConfigMap delivery", codex.ErrActivationUnknown)
	}
	if err != nil {
		return fmt.Errorf("reconcile configmap: %w", err)
	}
	sha := HashOMPContent([]byte(projection.ModelCatalogJSON))
	if current != nil {
		result := c.activateCentralCatalog(ctx, containerID, serverID, sha, current)
		c.environment.AuditFor(context.WithoutCancel(ctx), CatalogActivatedAction, "container:"+containerID, map[string]any{"profile": profileID, "operationId": operationID, "result": result})
		return nil
	}
	if c.reloader == nil {
		return fmt.Errorf("catalog configuration delivered; activation unavailable; Pod preserved")
	}
	reloadCtx, reloadCancel := context.WithTimeout(ctx, 260*time.Second)
	defer reloadCancel()
	result, err := c.reloader.ReloadCatalog(reloadCtx, containerID, sha)
	if err != nil {
		return fmt.Errorf("%w; Pod preserved: %w", codex.ErrActivationUnknown, err)
	}
	c.environment.AuditFor(ctx, "container.catalog.activated", "container:"+containerID, map[string]any{"profile": profileID, "operationId": operationID, "result": result})
	return nil
}
