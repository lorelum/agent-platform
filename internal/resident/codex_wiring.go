package resident

import (
	"fmt"

	"github.com/lorelum/agent-platform/internal/agents/codex"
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
