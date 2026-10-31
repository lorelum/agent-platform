package agentconfig

import (
	"fmt"

	"context"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/native/codex"
)

// 本文件集中常驻供给中 Codex 专属的接线：平台读取框架/绑定事实与存储数据，
// codex 包解释并准备原生内容（ADR 0024）。

// CheckCatalogFramework 要求容器与 profile 同属支持 catalog 的 agent。
func CheckCatalogFramework(containerFramework string, profile CatalogProfile) error {
	if containerFramework != codex.Framework || profile.Framework != containerFramework {
		return fmt.Errorf("%w: catalog profile %s framework %q 与容器 %q 不符", apperr.ErrConflict, profile.ID, profile.Framework, containerFramework)
	}
	return nil
}

// ValidateCatalogBinding checks native renderability before accepting a binding.
func ValidateCatalogBinding(containerFramework string, profile CatalogProfile) error {
	if err := CheckCatalogFramework(containerFramework, profile); err != nil {
		return err
	}
	if err := codex.ValidateCatalogData(profile.DataJSON); err != nil {
		return fmt.Errorf("catalog profile %s: %w", profile.ID, err)
	}
	return nil
}

type CatalogStore interface {
	GetCatalogProfile(context.Context, string) (CatalogProfile, error)
	ListCatalogProfiles(context.Context) ([]CatalogProfile, error)
	UpdateCatalogProfile(context.Context, string, *CatalogProfile) error
}
type CodexService struct{ store CatalogStore }

func NewCodexService(store CatalogStore) *CodexService { return &CodexService{store: store} }
func (s *CodexService) PrepareCodex(ctx context.Context, framework, profileID string) (codex.Config, error) {
	var data *string
	if profileID != "" {
		profile, err := s.store.GetCatalogProfile(ctx, profileID)
		if err != nil {
			return codex.Config{}, fmt.Errorf("load catalog profile %s: %w", profileID, err)
		}
		if err := CheckCatalogFramework(framework, profile); err != nil {
			return codex.Config{}, err
		}
		data = &profile.DataJSON
	}
	prepared, err := codex.PrepareConfig(data)
	if err != nil {
		return codex.Config{}, fmt.Errorf("prepare catalog profile %s: %w", profileID, err)
	}
	return prepared, nil
}
func ValidateCatalogSource(profile CatalogProfile) error {
	if profile.Framework == codex.Framework {
		if err := codex.ValidateCatalogData(profile.DataJSON); err != nil {
			return err
		}
	}
	if profile.UpstreamAlias != "" && !IsValidUpstreamAlias(profile.UpstreamAlias) {
		return fmt.Errorf("invalid upstreamAlias: %w", apperr.ErrInvalid)
	}
	return nil
}

func (s *CodexService) References(ctx context.Context, alias string) ([]string, error) {
	if s.store == nil {
		return nil, nil
	}
	profiles, err := s.store.ListCatalogProfiles(ctx)
	if err != nil {
		return nil, err
	}
	refs := make([]string, 0)
	for _, p := range profiles {
		if p.UpstreamAlias == alias {
			refs = append(refs, p.ID)
		}
	}
	return refs, nil
}

// RebindReferences 把引用 from 的 profile 改绑到 to（改名编排的第二段）。返回
// 已重绑与失败清单；失败不回滚（键名已改，回滚只会制造二次悬空引用）。
func (s *CodexService) RebindReferences(ctx context.Context, from, to string) ([]string, []map[string]string) {
	rebound := []string{}
	failed := []map[string]string{}
	if s.store == nil {
		return rebound, failed
	}
	profiles, err := s.store.ListCatalogProfiles(ctx)
	if err != nil {
		return rebound, []map[string]string{{"profileId": "*", "reason": "list catalog profiles failed"}}
	}
	for _, p := range profiles {
		if p.UpstreamAlias != from {
			continue
		}
		next := p
		next.UpstreamAlias = to
		if err := s.store.UpdateCatalogProfile(ctx, p.ID, &next); err != nil {
			failed = append(failed, map[string]string{"profileId": p.ID, "reason": "update catalog profile failed"})
			continue
		}
		rebound = append(rebound, p.ID)
	}
	return rebound, failed
}
