package resident

import (
	"context"
	"fmt"

	"github.com/lorelum/agent-platform/internal/agents/codex"
	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/storage"
)

// 本文件集中常驻供给中 Codex 专属的接线：平台读取框架/绑定事实与存储数据，
// codex 包解释并准备原生内容（ADR 0024）。

// checkCatalogFramework 要求容器与 profile 同属支持 catalog 的 agent。
func checkCatalogFramework(containerFramework string, profile storage.CatalogProfile) error {
	if containerFramework != codex.Framework || profile.Framework != containerFramework {
		return fmt.Errorf("%w: catalog profile %s framework %q 与容器 %q 不符", storage.ErrConflict, profile.ID, profile.Framework, containerFramework)
	}
	return nil
}

// validateCatalogProfile 在受理/绑定时前移全深度校验：坏 data_json 不留到供给链才爆。
func validateCatalogProfile(containerFramework string, profile storage.CatalogProfile) error {
	if err := checkCatalogFramework(containerFramework, profile); err != nil {
		return err
	}
	if err := codex.ValidateCatalogData(profile.DataJSON); err != nil {
		return fmt.Errorf("catalog profile %s: %w", profile.ID, err)
	}
	return nil
}

// preparedConfig 读取容器绑定的 catalog profile 并交 codex 准备原生配置；
// 绑定 profile 读取/渲染失败显式返回（不静默回落 baseline）。
func (c *Creator) preparedConfig(ctx context.Context, container storage.Container) (k8s.ConfigProjection, error) {
	var catalogData *string
	if container.CatalogProfileID != "" {
		profile, err := c.store.GetCatalogProfile(ctx, container.CatalogProfileID)
		if err != nil {
			return k8s.ConfigProjection{}, fmt.Errorf("load catalog profile %s: %w", container.CatalogProfileID, err)
		}
		// Recheck stored framework facts: profiles can change after binding.
		if err := checkCatalogFramework(container.Framework, profile); err != nil {
			return k8s.ConfigProjection{}, err
		}
		catalogData = &profile.DataJSON
	}
	prepared, err := codex.PrepareConfig(container.ConfigJSON, catalogData)
	if err != nil {
		return k8s.ConfigProjection{}, fmt.Errorf("prepare catalog profile %s: %w", container.CatalogProfileID, err)
	}
	return k8s.ConfigProjection(prepared), nil
}
