package customruntime

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
)

func TestSkillDirsMatchRepositoryRunnerSkills(t *testing.T) {
	b := Inventory()
	skillsRoot := filepath.Join("..", "..", "..", "agents", "omp", "resident", "runner", "skills")
	var repoDirs []string
	entries, err := os.ReadDir(skillsRoot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read repository runner skills dir: %v", err)
	}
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
	if !Compatible(Version, Version) || Compatible(Version, "ap-custom/v1") || Compatible("ap-custom/v1", Version) {
		t.Fatal("runtime compatibility must require exact version match")
	}
	for _, m := range []wire.Manifest{
		{NativeTools: []string{"read"}},
		{NativeTools: []string{"bash"}, Tools: []string{wire.ResultTool}, ToolPolicies: map[string]string{wire.ResultTool: "allow"}},
		{},
		{Tools: []string{wire.ResultTool}, ToolPolicies: map[string]string{wire.ResultTool: "deny"}},
	} {
		if !b.Allows(m) {
			t.Fatalf("selection unavailable: %+v", m)
		}
	}
	for _, m := range []wire.Manifest{
		{NativeTools: []string{"read", "read"}}, {NativeTools: []string{"python"}},
		{Skills: map[string]string{"sample-skill": ""}},
		{MCPTools: []wire.MCPToolRef{{SourceID: "mcp-111111111111111111111111", ToolName: "lookup", Policy: "allow"}}},
		{Tools: []string{wire.ResultTool}, ToolPolicies: map[string]string{wire.ResultTool: ""}},
	} {
		if b.Allows(m) {
			t.Fatalf("unauthorized selection admitted: %+v", m)
		}
	}
	b.NativeTools = slices.Delete(b.NativeTools, 0, 1)
	other, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ParseInstalled(other); err == nil {
		t.Fatal("incompatible Worker asset accepted under same release ID")
	}
	if _, err = ParseInstalled([]byte(`{"version":"ap-custom/v1"}`)); err == nil {
		t.Fatal("retired v1 asset accepted")
	}
}

func TestFixtureBundleAllowsSkillDirsAndMCPTools(t *testing.T) {
	const sourceID = "mcp-111111111111111111111111"
	fixture := Bundle{
		Version:      Version,
		NativeTools:  []string{"read", "bash"},
		Skills:       map[string]string{},
		SkillDirs:    []string{"sample-skill", "triage-notes"},
		Tools:        []string{wire.ResultTool},
		ToolPolicies: map[string]string{wire.ResultTool: "allow"},
		MCPTools: []wire.MCPToolRef{
			{SourceID: sourceID, ToolName: "lookup", Policy: "allow"},
			{SourceID: sourceID, ToolName: "search", Policy: "ask"},
		},
	}
	for _, m := range []wire.Manifest{
		{NativeTools: []string{"read"}, Skills: map[string]string{"sample-skill": ""}},
		{Skills: map[string]string{"sample-skill": SkillDirMarker("sample-skill")}},
		{Skills: map[string]string{"triage-notes": ""}},
		{NativeTools: []string{"bash"}, Tools: []string{wire.ResultTool}, ToolPolicies: map[string]string{wire.ResultTool: "allow"}, MCPTools: []wire.MCPToolRef{{SourceID: sourceID, ToolName: "lookup", Policy: "allow"}}},
		{MCPTools: []wire.MCPToolRef{{SourceID: sourceID, ToolName: "search", Policy: "allow"}}},
	} {
		if !fixture.Allows(m) {
			t.Fatalf("fixture selection unavailable: %+v", m)
		}
	}
	for _, m := range []wire.Manifest{
		{Skills: map[string]string{"sample-skill": "replaced skill"}},
		{MCPTools: []wire.MCPToolRef{{SourceID: sourceID, ToolName: "search", Policy: "invalid"}}},
		{MCPTools: []wire.MCPToolRef{{SourceID: "mcp-222222222222222222222222", ToolName: "lookup", Policy: "allow"}}},
	} {
		if fixture.Allows(m) {
			t.Fatalf("unauthorized fixture selection admitted: %+v", m)
		}
	}
	cat := fixture.Catalog()
	for name, kind := range map[string]string{"sample-skill": "skill", "triage-notes": "skill", wire.ResultTool: "tool", "lookup": "mcp"} {
		if !slices.ContainsFunc(cat.Capabilities, func(c Capability) bool {
			return c.Name == name && c.Kind == kind && c.Status == "declared"
		}) {
			t.Fatalf("fixture catalog missing %s/%s: %+v", kind, name, cat.Capabilities)
		}
	}
}
