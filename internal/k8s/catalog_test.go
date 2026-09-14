package k8s

import (
	"encoding/json"
	"strings"
	"testing"
)

const testBaseCatalog = `{"models":[
  {"slug":"deepseek/deepseek-v4-flash","display_name":"deepseek-v4-flash","description":"deepseek-v4-flash",
   "context_window":400000,"max_context_window":400000,"effective_context_window_percent":95,
   "supported_reasoning_levels":["low","medium","high"],"default_reasoning_level":"medium",
   "apply_patch_tool_type":null,"model_messages":{"approvals":null},"input_modalities":["text"],
   "supports_parallel_tool_calls":true,"comp_hash":"2911","base_instructions":"..."}
]}`

func TestRenderModelCatalogFourFieldMapping(t *testing.T) {
	entries := []CatalogEntry{{
		DisplayName:     "GPT-5.6 Luna",
		Model:           "gpt-5.6-luna",
		ContextWindow:   400000,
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
	if m["slug"] != "gpt-5.6-luna" || m["display_name"] != "GPT-5.6 Luna" {
		t.Fatalf("四字段映射错: slug=%v display=%v", m["slug"], m["display_name"])
	}
	if m["context_window"] != float64(400000) || m["max_context_window"] != float64(400000) {
		t.Fatalf("窗口映射错: %v/%v", m["context_window"], m["max_context_window"])
	}
	levels, _ := m["supported_reasoning_levels"].([]any)
	if len(levels) != 3 || m["default_reasoning_level"] != "low" {
		t.Fatalf("档位映射错: %v default=%v", levels, m["default_reasoning_level"])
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

func TestRenderModelCatalogMultipleEntriesAndSortedLevels(t *testing.T) {
	entries := []CatalogEntry{
		{DisplayName: "B", Model: "m-b", ContextWindow: 128000, ReasoningLevels: []string{"high", "low"}},
		{DisplayName: "A", Model: "m-a", ContextWindow: 256000, ReasoningLevels: []string{"medium"}, DefaultReasoning: "medium"},
	}
	out, err := RenderModelCatalog(testBaseCatalog, entries)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Models []struct {
			Slug   string   `json:"slug"`
			Levels []string `json:"supported_reasoning_levels"`
		} `json:"models"`
	}
	_ = json.Unmarshal([]byte(out), &doc)
	if len(doc.Models) != 2 || doc.Models[0].Slug != "m-b" || doc.Models[1].Slug != "m-a" {
		t.Fatalf("多条目渲染错: %+v", doc.Models)
	}
	if doc.Models[0].Levels[0] != "high" || doc.Models[0].Levels[1] != "low" {
		t.Fatalf("档位应按字典序: %v", doc.Models[0].Levels)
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
	}
	for _, tc := range cases {
		_, err := RenderModelCatalog(tc.base, tc.entries)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("%s: 期望报错含 %q，got %v", tc.name, tc.wantErr, err)
		}
	}
}

// TestRenderModelCatalogAgainstEmbeddedBaseline 用真实 embed baseline 做
// 模板渲染——防 fixture 与真实 30+ 字段模板脱节（深嵌套字段须原样继承）。
func TestRenderModelCatalogAgainstEmbeddedBaseline(t *testing.T) {
	entries := []CatalogEntry{
		{DisplayName: "GLM-5", Model: "glm-5", ContextWindow: 200000, ReasoningLevels: []string{"medium", "high"}},
	}
	out, err := RenderModelCatalog(DefaultConfigProjection().ModelCatalogJSON, entries)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("真实模板渲染产物不是合法 JSON: %v", err)
	}
	m := doc.Models[0]
	if m["slug"] != "glm-5" || m["apply_patch_tool_type"] != nil {
		t.Fatalf("真实模板渲染错: slug=%v apply_patch=%v", m["slug"], m["apply_patch_tool_type"])
	}
	if m["model_messages"] == nil || m["base_instructions"] == nil {
		t.Fatalf("大字段未继承模板: model_messages=%v base_instructions=%v", m["model_messages"], m["base_instructions"])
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
