// Package customruntime describes the approved AP runtime, not a Worker observation.
package customruntime

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"slices"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
)

const (
	// Version is the CP/Worker compatibility ID, not a repository revision or resource release.
	Version            = wire.ManagedSelectionVersion
	LegacyVersion      = "ap-custom/v1"
	SkillName          = "daily-report"
	SkillVersion       = "daily-report/v1"
	ReportVersion      = "save_report/v1"
	MCPProtocolVersion = "2025-03-26"
	ReportPolicy       = "allow"
	MCPSourceID        = "mcp-000000000000000000000492"
	MCPToolName        = "lookup"
	MCPPolicy          = "allow"
)

type Capability struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Version  string `json:"version"`
	SourceID string `json:"sourceId,omitempty"`
	Policy   string `json:"policy,omitempty"`
	Status   string `json:"status"`
	Reason   string `json:"reason,omitempty"`
}

type ResourceCatalog struct {
	Capabilities []Capability `json:"capabilities"`
}

//go:embed custom-runtime.json
var installed []byte

//go:embed legacy-v1.json
var legacy []byte

type Bundle struct {
	Version      string            `json:"version"`
	NativeTools  []string          `json:"nativeTools,omitempty"`
	Skills       map[string]string `json:"skills"`
	SkillDirs    []string          `json:"skillDirs,omitempty"`
	Tools        []string          `json:"tools"`
	ToolPolicies map[string]string `json:"toolPolicies"`
	MCPTools     []wire.MCPToolRef `json:"mcpTools"`
}

// SkillDirMarker is the stable revision value recorded in Definition.Skills for
// repository-managed directory skills under agents/omp/resident/runner/skills/.
func SkillDirMarker(name string) string { return "dir:" + name }

// Pre-directory v2 revisions persisted these exact inline bodies in SQLite.
// Retaining them here keeps existing revisions executable and editable across
// upgrades and lets CP downgrade wire selectors to "" for older v2 Workers.
var legacyV2InlineSkills = map[string]string{
	"daily-report":    "Write a concise daily report from the supplied work record. Separate completed work, blockers and next actions. Mark missing evidence explicitly; do not invent activity.",
	"handoff-summary": "Summarize the supplied handoff notes. Identify completed work, open questions, and the next owner's first action.",
}

func IsLegacyV2InlineSkill(name string) bool {
	_, ok := legacyV2InlineSkills[name]
	return ok
}

func MatchesLegacyV2InlineSkill(name, text string) bool {
	body, ok := legacyV2InlineSkills[name]
	return ok && text == body
}

func (b Bundle) HasSkillDir(name string) bool { return slices.Contains(b.SkillDirs, name) }

func decode(data []byte) Bundle {
	var b Bundle
	if err := json.Unmarshal(data, &b); err != nil {
		panic(err) // Invalid embedded release asset.
	}
	return b
}

func Inventory() Bundle       { return decode(installed) }
func LegacyInventory() Bundle { return decode(legacy) }

var policyDefaults = Inventory()

// RequiresPolicyOverrides compares selected v2 policies with the release defaults.
func RequiresPolicyOverrides(policies map[string]string, refs []wire.MCPToolRef) bool {
	for name, policy := range policies {
		if policyDefaults.ToolPolicies[name] != policy {
			return true
		}
	}
	for _, ref := range refs {
		if !slices.Contains(policyDefaults.MCPTools, ref) {
			return true
		}
	}
	return false
}

func ParseInstalled(data []byte) (Bundle, error) {
	if bytes.Equal(data, legacy) {
		return LegacyInventory(), nil
	}
	if !bytes.Equal(data, installed) {
		return Bundle{}, errors.New("installed custom runtime differs from bridge inventory")
	}
	return Inventory(), nil
}

func Compatible(required, observed string) bool {
	return required == observed || required == LegacyVersion && observed == Version
}

// Allows validates definition-owned selectors against the bound asset release.
func (b Bundle) Allows(m wire.Manifest) bool {
	seen := make(map[string]bool, len(m.NativeTools)+len(m.Tools))
	for _, name := range m.NativeTools {
		if seen[name] || !slices.Contains(b.NativeTools, name) {
			return false
		}
		seen[name] = true
	}
	if len(m.Tools) != len(m.ToolPolicies) {
		return false
	}
	for _, name := range m.Tools {
		policy := m.ToolPolicies[name]
		if seen[name] || !slices.Contains(b.Tools, name) || !wire.ValidToolPolicy(policy) ||
			(b.Version == LegacyVersion && policy != b.ToolPolicies[name]) {
			return false
		}
		seen[name] = true
	}
	for name, text := range m.Skills {
		if b.HasSkillDir(name) {
			if text != "" && text != SkillDirMarker(name) && !MatchesLegacyV2InlineSkill(name, text) {
				return false
			}
			continue
		}
		body, ok := b.Skills[name]
		if !ok || text != "" && text != body {
			return false
		}
	}
	if !wire.ValidMCPTools(m.MCPTools) {
		return false
	}
	for _, ref := range m.MCPTools {
		if !wire.RegisteredMCPTool(b.MCPTools, ref) || (b.Version == LegacyVersion && !slices.Contains(b.MCPTools, ref)) {
			return false
		}
	}
	return true
}

func Catalog() ResourceCatalog {
	return Inventory().Catalog()
}

func (b Bundle) Catalog() ResourceCatalog {
	var c ResourceCatalog
	add := func(kind, name, version, policy, source string) {
		c.Capabilities = append(c.Capabilities, Capability{Kind: kind, Name: name, Version: version, Policy: policy, SourceID: source, Status: "declared"})
	}
	for _, name := range b.NativeTools {
		add("nativeTool", name, b.Version, "", "")
	}
	skillNames := slices.Clone(b.SkillDirs)
	for name := range b.Skills {
		if !slices.Contains(skillNames, name) {
			skillNames = append(skillNames, name)
		}
	}
	slices.Sort(skillNames)
	for _, name := range skillNames {
		add("skill", name, name+"/v1", "", "")
	}
	for _, name := range b.Tools {
		add("tool", name, name+"/v1", b.ToolPolicies[name], "")
	}
	for _, ref := range b.MCPTools {
		add("mcp", ref.ToolName, MCPProtocolVersion, ref.Policy, ref.SourceID)
	}
	return c
}
