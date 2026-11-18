package environment

import "maps"

// ResidentRelease is evidence from one successful trusted publication, not the
// administrator's mutable candidate registration.
type ResidentRelease struct {
	Tag         string              `json:"tag"`
	URL         string              `json:"url"`
	Combination ResidentCombination `json:"-"`
}

func SameResidentImages(a, b ResidentCombination) bool {
	return a.Base == b.Base && maps.Equal(a.Agents, b.Agents)
}

func SameResidentCombination(a, b ResidentCombination) bool {
	return SameResidentImages(a, b) && a.GHVersion == b.GHVersion && a.MCPVersion == b.MCPVersion && a.LarkVersion == b.LarkVersion && a.PluginInstallVersion == b.PluginInstallVersion
}
