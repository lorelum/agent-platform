// Package customruntime describes the approved AP runtime, not a Worker observation.
package customruntime

import wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"

const (
	// Version is the CP/Worker compatibility ID, not a repository revision or resource release.
	Version            = "ap-custom/v1"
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
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Version string `json:"version"`
	Policy  string `json:"policy,omitempty"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
}

type ResourceCatalog struct {
	Capabilities []Capability `json:"capabilities"`
}

func Catalog() ResourceCatalog {
	return ResourceCatalog{Capabilities: []Capability{
		{Kind: "skill", Name: SkillName, Version: SkillVersion, Status: "declared"},
		{Kind: "tool", Name: wire.ReportTool, Version: ReportVersion, Policy: ReportPolicy, Status: "declared"},
		{Kind: "mcp", Name: MCPToolName, Version: MCPProtocolVersion, Policy: MCPPolicy, Status: "declared"},
	}}
}
