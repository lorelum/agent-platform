package codex

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// 模板形态对齐真实 baseline（live 对拍发现）：supported_reasoning_levels
// 是对象数组（{"description":…,"effort":…}），不是字符串数组。
const testBaseCatalog = `{"models":[
  {"slug":"deepseek/deepseek-v4-flash","display_name":"deepseek-v4-flash","description":"deepseek-v4-flash",
   "context_window":400000,"max_context_window":400000,"effective_context_window_percent":95,
   "supported_reasoning_levels":[
     {"description":"Fast responses with lighter reasoning","effort":"low"},
     {"description":"Balances speed and reasoning depth for everyday tasks","effort":"medium"},
     {"description":"Greater reasoning depth for complex problems","effort":"high"},
     {"description":"Extra high reasoning depth for complex problems","effort":"xhigh"}],
   "default_reasoning_level":"medium",
   "apply_patch_tool_type":null,"model_messages":{"approvals":null},"input_modalities":["text"],
   "supports_parallel_tool_calls":true,"comp_hash":"2911","base_instructions":"..."}
]}`

func TestRenderModelCatalogFourFieldMapping(t *testing.T) {
	entries := []CatalogEntry{{
		DisplayName:     "GPT-5.6 Luna",
		Model:           "gpt-5.6-luna",
		ContextWindow:   400000,
		SupportsImages:  true,
		ReasoningLevels: []string{"low", "medium", "high"},
	}}
	out, err := RenderModelCatalog(testBaseCatalog, entries)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("渲染产物不是合法 JSON: %v", err)
	}
	if len(doc.Models) != 1 {
		t.Fatalf("条目数 = %d", len(doc.Models))
	}
	m := doc.Models[0]
	if got, _ := json.Marshal(m["input_modalities"]); string(got) != `["text","image"]` {
		t.Fatalf("vision entry modalities = %s", got)
	}
	if m["slug"] != "gpt-5.6-luna" || m["display_name"] != "GPT-5.6 Luna" {
		t.Fatalf("四字段映射错: slug=%v display=%v", m["slug"], m["display_name"])
	}
	if m["context_window"] != float64(400000) || m["max_context_window"] != float64(400000) {
		t.Fatalf("窗口映射错: %v/%v", m["context_window"], m["max_context_window"])
	}
	// 档位输出必须与模板同构（对象数组），description 继承模板同档位
	levels, _ := m["supported_reasoning_levels"].([]any)
	if len(levels) != 3 || m["default_reasoning_level"] != "low" {
		t.Fatalf("档位映射错: %v default=%v", levels, m["default_reasoning_level"])
	}
	first, _ := levels[0].(map[string]any)
	if first["effort"] != "low" || first["description"] != "Fast responses with lighter reasoning" {
		t.Fatalf("档位对象形态错: %v", first)
	}
	// 模板继承字段
	if m["comp_hash"] != "2911" || m["model_messages"] == nil {
		t.Fatalf("模板常量字段未继承: comp_hash=%v model_messages=%v", m["comp_hash"], m["model_messages"])
	}
	// 反向验收：apply_patch_tool_type 保持 null
	if m["apply_patch_tool_type"] != nil {
		t.Fatalf("apply_patch_tool_type 必须 null，got %v", m["apply_patch_tool_type"])
	}
}

// TestRenderModelCatalogPreservesLevelOrder 档位保留 profile 给定顺序
// （语义序 low→medium→high→xhigh 由调用方保证）——字典序排序会打乱展示序
// （live 对拍发现：high<low<medium<xhigh ≠ baseline 序）。
func TestRenderModelCatalogPreservesLevelOrder(t *testing.T) {
	entries := []CatalogEntry{
		{DisplayName: "B", Model: "m-b", ContextWindow: 128000, ReasoningLevels: []string{"low", "xhigh", "medium", "high"}, DefaultReasoning: "medium"},
	}
	out, err := RenderModelCatalog(testBaseCatalog, entries)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Models []struct {
			Slug   string `json:"slug"`
			Levels []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
		} `json:"models"`
	}
	_ = json.Unmarshal([]byte(out), &doc)
	got := make([]string, 0, len(doc.Models[0].Levels))
	for _, l := range doc.Models[0].Levels {
		got = append(got, l.Effort)
	}
	want := []string{"low", "xhigh", "medium", "high"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("档位顺序被改变: %v（应保留输入序 %v）", got, want)
		}
	}
}

// TestRenderModelCatalogCustomLevelDescription 模板未覆盖的自定义档位：
// effort 保留、description 留空（描述仅 UI 展示，不承载语义）。
func TestRenderModelCatalogCustomLevelDescription(t *testing.T) {
	entries := []CatalogEntry{
		{DisplayName: "X", Model: "m-x", ContextWindow: 1000, ReasoningLevels: []string{"minimal"}},
	}
	out, err := RenderModelCatalog(testBaseCatalog, entries)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Models []struct {
			Levels []map[string]any `json:"supported_reasoning_levels"`
		} `json:"models"`
	}
	_ = json.Unmarshal([]byte(out), &doc)
	if doc.Models[0].Levels[0]["effort"] != "minimal" || doc.Models[0].Levels[0]["description"] != "" {
		t.Fatalf("自定义档位渲染错: %v", doc.Models[0].Levels[0])
	}
}

func TestRenderModelCatalogFailClosed(t *testing.T) {
	cases := []struct {
		name    string
		base    string
		entries []CatalogEntry
		wantErr string
	}{
		{"无条目", testBaseCatalog, nil, "无条目"},
		{"字段缺窗口", testBaseCatalog, []CatalogEntry{{DisplayName: "x", Model: "m", ContextWindow: 0, ReasoningLevels: []string{"low"}}}, "字段不全"},
		{"无档位", testBaseCatalog, []CatalogEntry{{DisplayName: "x", Model: "m", ContextWindow: 1, ReasoningLevels: nil}}, "字段不全"},
		{"默认档位不在列表", testBaseCatalog, []CatalogEntry{{DisplayName: "x", Model: "m", ContextWindow: 1, ReasoningLevels: []string{"low"}, DefaultReasoning: "high"}}, "不在 reasoningLevels"},
		{"坏模板", `{"models":[]`, []CatalogEntry{{DisplayName: "x", Model: "m", ContextWindow: 1, ReasoningLevels: []string{"low"}}}, "baseline catalog 解析失败"},
		{"模板无条目", `{"models":[]}`, []CatalogEntry{{DisplayName: "x", Model: "m", ContextWindow: 1, ReasoningLevels: []string{"low"}}}, "无模板条目"},
		{"模板档位字符串数组", `{"models":[{"slug":"t","supported_reasoning_levels":["low"]}]}`, []CatalogEntry{{DisplayName: "x", Model: "m", ContextWindow: 1, ReasoningLevels: []string{"low"}}}, "不是对象形态"},
		{"模板档位缺 effort", `{"models":[{"slug":"t","supported_reasoning_levels":[{"description":"d"}]}]}`, []CatalogEntry{{DisplayName: "x", Model: "m", ContextWindow: 1, ReasoningLevels: []string{"low"}}}, "缺 effort"},
	}
	for _, tc := range cases {
		_, err := RenderModelCatalog(tc.base, tc.entries)
		if !errors.Is(err, ErrInvalidSpec) || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("%s: 期望报错含 %q，got %v", tc.name, tc.wantErr, err)
		}
	}
}

// TestRenderModelCatalogAgainstEmbeddedBaseline 用真实 embed baseline 做
// 模板渲染——防 fixture 与真实 30+ 字段模板脱节（深嵌套字段须原样继承；
// 档位形态与 baseline 同构——live 对拍发现的形态 bug 回归）。
func TestRenderModelCatalogAgainstEmbeddedBaseline(t *testing.T) {
	entries := []CatalogEntry{
		{DisplayName: "GLM-5", Model: "glm-5", ContextWindow: 200000, ReasoningLevels: []string{"low", "medium", "high", "xhigh"}, DefaultReasoning: "medium"},
		{DisplayName: "Other", Model: "other", ContextWindow: 128000, ReasoningLevels: []string{"low"}},
	}
	out, err := RenderModelCatalog(DefaultConfig().ModelCatalogJSON, entries)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("真实模板渲染产物不是合法 JSON: %v", err)
	}
	if len(doc.Models) != 2 || doc.Models[1]["slug"] != "other" || doc.Models[1]["model_messages"] == nil {
		t.Fatalf("single template must render multiple profile models: %v", doc.Models)
	}
	m := doc.Models[0]
	if m["slug"] != "glm-5" || m["apply_patch_tool_type"] != nil {
		t.Fatalf("真实模板渲染错: slug=%v apply_patch=%v", m["slug"], m["apply_patch_tool_type"])
	}
	if m["model_messages"] == nil || m["base_instructions"] == nil {
		t.Fatalf("大字段未继承模板: model_messages=%v base_instructions=%v", m["model_messages"], m["base_instructions"])
	}
	// 与 baseline 模板同一条目的档位逐项对拍（形态 + description 全等）
	var baseline struct {
		Models []map[string]any `json:"models"`
	}
	_ = json.Unmarshal([]byte(DefaultConfig().ModelCatalogJSON), &baseline)
	wantLevels, _ := baseline.Models[0]["supported_reasoning_levels"].([]any)
	gotLevels, _ := m["supported_reasoning_levels"].([]any)
	if len(gotLevels) != 4 {
		t.Fatalf("档位数错: %v", gotLevels)
	}
	for i := range wantLevels {
		want, _ := wantLevels[i].(map[string]any)
		got, _ := gotLevels[i].(map[string]any)
		if got["effort"] != want["effort"] || got["description"] != want["description"] {
			t.Fatalf("档位 %d 与 baseline 不同构: %v vs %v", i, got, want)
		}
	}
}

func TestParseCatalogEntries(t *testing.T) {
	if _, err := ParseCatalogEntries(`{"entries":[{"displayName":"A","model":"m-a","contextWindow":1,"reasoningLevels":["low"]}]}`); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseCatalogEntries(`{}`); err == nil || !strings.Contains(err.Error(), "无条目") {
		t.Fatalf("空 entries 应报错: %v", err)
	}
	if _, err := ParseCatalogEntries(`not-json`); err == nil {
		t.Fatal("坏 JSON 应报错")
	}
}
