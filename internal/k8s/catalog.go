package k8s

import (
	"encoding/json"
	"fmt"
	"sort"
)

// CatalogEntry 是 catalog profile data_json 的条目（四字段模型，对齐
// cc-switch 已验证的模型映射交互：显示名 / 实际请求模型 / 上下文窗口 /
// 思考档位）。存储侧 data_json 即 {"entries": [CatalogEntry...]}。
type CatalogEntry struct {
	// DisplayName 菜单显示名（codex /model 列表中的 display_name）。
	DisplayName string `json:"displayName"`
	// Model 实际请求模型（codex 条目 slug，请求发往上游的模型名）。
	Model string `json:"model"`
	// ContextWindow 上下文窗口（token 数，同时写入 context_window 与
	// max_context_window）。
	ContextWindow int `json:"contextWindow"`
	// ReasoningLevels 思考档位（codex supported_reasoning_levels；顺序即
	// 展示顺序）。
	ReasoningLevels []string `json:"reasoningLevels"`
	// DefaultReasoning 默认档位（缺省取 ReasoningLevels 首位）。
	DefaultReasoning string `json:"defaultReasoning,omitempty"`
}

// ParseCatalogEntries 解析 profile data_json（fail-closed：空/坏格式/缺
// 条目均报错，不静默回落 baseline catalog）。
func ParseCatalogEntries(dataJSON string) ([]CatalogEntry, error) {
	var doc struct {
		Entries []CatalogEntry `json:"entries"`
	}
	if err := json.Unmarshal([]byte(dataJSON), &doc); err != nil {
		return nil, fmt.Errorf("%w: catalog profile data_json 解析失败: %v", ErrInvalidSpec, err)
	}
	if len(doc.Entries) == 0 {
		return nil, fmt.Errorf("%w: catalog profile 无条目", ErrInvalidSpec)
	}
	return doc.Entries, nil
}

// ValidateCatalogData 全深度校验 profile data_json（Parse + Render）。
// 写路径（CRUD / 绑定 / 激活受理）统一用它：Parse 只拦「不可解析/无条目」，
// 字段完整性与 defaultReasoning ∈ reasoningLevels 在 Render 才拦——只 Parse
// 会放行零值字段条目，入库后经「reconcile 渲染成功修 CM 但永不重启 pod」
// 形成静默半完成（review #112 F1）。全深度校验保证「入库/绑定的 codex
// profile 必可渲染」。
func ValidateCatalogData(dataJSON string) error {
	entries, err := ParseCatalogEntries(dataJSON)
	if err != nil {
		return err
	}
	_, err = RenderModelCatalog(DefaultConfigProjection().ModelCatalogJSON, entries)
	return err
}

// RenderModelCatalog 以 baseCatalogJSON 的首条目为模板克隆出完整 codex
// model_catalog_json：动态字段（slug / display_name / description /
// context_window / max_context_window / supported_reasoning_levels /
// default_reasoning_level）来自四字段，其余常量字段（model_messages /
// base_instructions 等）继承模板——四字段之外的复杂度不进 profile schema。
// apply_patch_tool_type 强制保持 null（#111 反向验收）。
func RenderModelCatalog(baseCatalogJSON string, entries []CatalogEntry) (string, error) {
	if len(entries) == 0 {
		return "", fmt.Errorf("%w: render catalog 无条目", ErrInvalidSpec)
	}
	var base struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal([]byte(baseCatalogJSON), &base); err != nil {
		return "", fmt.Errorf("%w: baseline catalog 解析失败: %v", ErrInvalidSpec, err)
	}
	if len(base.Models) == 0 {
		return "", fmt.Errorf("%w: baseline catalog 无模板条目", ErrInvalidSpec)
	}

	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		if e.Model == "" || e.DisplayName == "" || e.ContextWindow <= 0 || len(e.ReasoningLevels) == 0 {
			return "", fmt.Errorf("%w: catalog 条目字段不全（model/displayName/contextWindow/reasoningLevels 均必填）: %+v", ErrInvalidSpec, e)
		}
		levels := append([]string(nil), e.ReasoningLevels...)
		sort.Strings(levels) // codex 对 supported_reasoning_levels 期望有序
		def := e.DefaultReasoning
		if def == "" {
			def = e.ReasoningLevels[0]
		}
		if !contains(levels, def) {
			return "", fmt.Errorf("%w: defaultReasoning %q 不在 reasoningLevels 内", ErrInvalidSpec, def)
		}
		item := cloneMap(base.Models[0])
		item["slug"] = e.Model
		item["display_name"] = e.DisplayName
		item["description"] = e.Model
		item["context_window"] = e.ContextWindow
		item["max_context_window"] = e.ContextWindow
		item["supported_reasoning_levels"] = levels
		item["default_reasoning_level"] = def
		item["apply_patch_tool_type"] = nil
		out = append(out, item)
	}
	rendered, err := json.Marshal(struct {
		Models []map[string]any `json:"models"`
	}{Models: out})
	if err != nil {
		return "", fmt.Errorf("%w: render catalog 序列化失败: %v", ErrInvalidSpec, err)
	}
	return string(rendered), nil
}

func cloneMap(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}
