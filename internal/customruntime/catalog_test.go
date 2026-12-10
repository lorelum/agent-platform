package customruntime

import (
	"encoding/json"
	"slices"
	"testing"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
)

func TestBoundReleaseSelections(t *testing.T) {
	b, err := ParseInstalled(installed)
	if err != nil || b.Version != Version {
		t.Fatalf("current asset: %v, %s", err, b.Version)
	}
	old := LegacyInventory()
	if old.Version != LegacyVersion || Compatible(Version, old.Version) || !Compatible(old.Version, Version) {
		t.Fatal("legacy runtime compatibility is directional")
	}
	for _, m := range []wire.Manifest{
		{NativeTools: []string{"read"}, Skills: map[string]string{SkillName: ""}},
		{NativeTools: []string{"bash"}, Tools: []string{wire.ReportTool}, ToolPolicies: map[string]string{wire.ReportTool: "allow"}, MCPTools: []wire.MCPToolRef{{SourceID: MCPSourceID, ToolName: MCPToolName, Policy: "allow"}}},
		{}, {Skills: map[string]string{"handoff-summary": ""}},
		{MCPTools: []wire.MCPToolRef{{SourceID: MCPSourceID, ToolName: "search", Policy: "allow"}}},
		{Tools: []string{wire.ReportTool}, ToolPolicies: map[string]string{wire.ReportTool: "deny"}},
	} {
		if !b.Allows(m) {
			t.Fatalf("selection unavailable: %+v", m)
		}
	}
	for _, m := range []wire.Manifest{
		{NativeTools: []string{"read", "read"}}, {NativeTools: []string{"python"}},
		{Skills: map[string]string{SkillName: "replaced skill"}},
		{MCPTools: []wire.MCPToolRef{{SourceID: MCPSourceID, ToolName: "search", Policy: "invalid"}}},
		{MCPTools: []wire.MCPToolRef{{SourceID: "mcp-000000000000000000000493", ToolName: MCPToolName, Policy: "allow"}}},
		{Tools: []string{wire.ReportTool}, ToolPolicies: map[string]string{wire.ReportTool: ""}},
	} {
		if b.Allows(m) {
			t.Fatalf("unauthorized selection admitted: %+v", m)
		}
	}
	if old.Allows(wire.Manifest{NativeTools: []string{"read"}}) || old.Allows(wire.Manifest{Skills: map[string]string{"handoff-summary": ""}}) {
		t.Fatal("new release entries leaked into v1")
	}
	b.NativeTools = slices.Delete(b.NativeTools, 0, 1)
	other, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ParseInstalled(other); err == nil {
		t.Fatal("incompatible Worker asset accepted under same release ID")
	}
}
