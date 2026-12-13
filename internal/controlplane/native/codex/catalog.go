package codex

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ErrInvalidSpec identifies malformed native configuration independently of cluster errors.
var ErrInvalidSpec = errors.New("codex: invalid worker spec")

// CatalogEntry describes one provider model in profile data_json.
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
	SupportsImages   bool   `json:"supportsImages,omitempty"`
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
	_, err = RenderModelCatalog(DefaultConfig().ModelCatalogJSON, entries)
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
	levelDescriptions, err := templateLevelDescriptions(base.Models[0])
	if err != nil {
		return "", err
	}

	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		if e.Model == "" || e.DisplayName == "" || e.ContextWindow <= 0 || len(e.ReasoningLevels) == 0 {
			return "", fmt.Errorf("%w: catalog 条目字段不全（model/displayName/contextWindow/reasoningLevels 均必填）: %+v", ErrInvalidSpec, e)
		}
		// 档位保留 profile 给定顺序（语义序 low→medium→high→…由调用方保证），
		// 不排序——baseline 展示序是语义序，字典序排序会打乱档位顺序
		// （live 对拍发现：high<low<medium<xhigh 字典序 ≠ baseline 序）。
		def := e.DefaultReasoning
		if def == "" {
			def = e.ReasoningLevels[0]
		}
		if !contains(e.ReasoningLevels, def) {
			return "", fmt.Errorf("%w: defaultReasoning %q 不在 reasoningLevels 内", ErrInvalidSpec, def)
		}
		item := cloneMap(base.Models[0])
		item["slug"] = e.Model
		item["display_name"] = e.DisplayName
		item["description"] = e.Model
		item["context_window"] = e.ContextWindow
		item["max_context_window"] = e.ContextWindow
		item["input_modalities"] = []string{"text"}
		if e.SupportsImages {
			item["input_modalities"] = []string{"text", "image"}
		}
		item["supported_reasoning_levels"] = reasoningLevelObjects(e.ReasoningLevels, levelDescriptions)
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

// cloneMap 顶层浅拷贝：嵌套值（数组/内层 map）与源共享引用。调用约定：只允许
// 整键替换（item["k"] = 新值），不得原地修改嵌套值——RenderModelCatalog 的
// 现有用法全部如此（渲染路径无并发修改，故浅拷贝安全且零开销）。若未来出现
// 原地改嵌套值的需要，先把本函数改为深拷贝再动调用方。
func cloneMap(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// templateLevelDescriptions 从模板条目提取档位名→描述映射。baseline 的
// supported_reasoning_levels 是对象数组（{"description":…,"effort":…}，
// live 对拍发现——不是字符串数组），渲染输出必须保持同构；形态不符
// fail-closed（embed baseline 是受控文件，形态漂移属构建错误）。
func templateLevelDescriptions(template map[string]any) (map[string]string, error) {
	raw, ok := template["supported_reasoning_levels"].([]any)
	if !ok {
		return nil, fmt.Errorf("%w: baseline catalog 模板 supported_reasoning_levels 不是数组", ErrInvalidSpec)
	}
	desc := make(map[string]string, len(raw))
	for _, item := range raw {
		obj, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: baseline catalog 档位不是对象形态", ErrInvalidSpec)
		}
		effort, _ := obj["effort"].(string)
		if effort == "" {
			return nil, fmt.Errorf("%w: baseline catalog 档位缺 effort 键", ErrInvalidSpec)
		}
		if d, ok := obj["description"].(string); ok {
			desc[effort] = d
		}
	}
	return desc, nil
}

// reasoningLevelObjects 把 profile 四字段的档位名列表渲染回 baseline 对象
// 形态；description 继承模板同档位（模板未覆盖的自定义档位留空——描述仅
// UI 展示用，不承载语义）。
func reasoningLevelObjects(levels []string, templateDesc map[string]string) []map[string]any {
	out := make([]map[string]any, 0, len(levels))
	for _, level := range levels {
		out = append(out, map[string]any{"effort": level, "description": templateDesc[level]})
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
