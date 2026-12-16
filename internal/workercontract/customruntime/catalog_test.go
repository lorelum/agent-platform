package customruntime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
)

func TestSkillDirsMatchRepositoryRunnerSkills(t *testing.T) {
	b := Inventory()
	skillsRoot := filepath.Join("..", "..", "..", "agents", "omp", "resident", "runner", "skills")
	entries, err := os.ReadDir(skillsRoot)
	if err != nil {
		t.Fatalf("read repository runner skills dir: %v", err)
	}
	var repoDirs []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !wire.ValidSkillName(name) {
			t.Fatalf("invalid runner skill directory name %q", name)
		}
		info, err := os.Stat(filepath.Join(skillsRoot, name, "SKILL.md"))
		if err != nil || info.IsDir() || info.Size() == 0 {
			t.Fatalf("runner skill %q missing non-empty SKILL.md: %v", name, err)
		}
		repoDirs = append(repoDirs, name)
	}
	slices.Sort(repoDirs)
	want := slices.Clone(b.SkillDirs)
	slices.Sort(want)
	if !slices.Equal(repoDirs, want) {
		t.Fatalf("custom-runtime.json skillDirs = %v, repo runner/skills = %v", want, repoDirs)
	}
	if len(b.Skills) != 0 {
		t.Fatalf("v2 custom-runtime.json must not embed inline skill bodies: %v", b.Skills)
	}
}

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
		{Skills: map[string]string{SkillName: SkillDirMarker(SkillName)}},
		{Skills: map[string]string{SkillName: legacyV2InlineSkills[SkillName]}},
		{Skills: map[string]string{"handoff-summary": legacyV2InlineSkills["handoff-summary"]}},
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
