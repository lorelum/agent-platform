package environment

import "maps"

func SameResidentImages(a, b ResidentCombination) bool {
	return a.Base == b.Base && maps.Equal(a.Agents, b.Agents)
}

func SameResidentCombination(a, b ResidentCombination) bool {
	return SameResidentImages(a, b) && a.GHVersion == b.GHVersion && a.MCPVersion == b.MCPVersion && a.LarkVersion == b.LarkVersion && a.PluginInstallVersion == b.PluginInstallVersion && a.WorkerTerminalVersion == b.WorkerTerminalVersion && a.WorkerSkillsVersion == b.WorkerSkillsVersion && a.OMPCustomImageVolumeVersion == b.OMPCustomImageVolumeVersion
}
