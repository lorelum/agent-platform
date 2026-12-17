// Package residentagents provides the compiled static manifest of supported resident agents.
// It carries only static identity, default asset/state topology, assembly target support,
// and recovery veto metadata; runtime capability facts stay with their owning domains.
package residentagents

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strings"
)

const (
	DeliveryInitCopy    = "init-copy"
	DeliveryImageVolume = "image-volume"
)

type Delivery struct {
	Mode              string `json:"mode"`
	VolumeName        string `json:"volumeName"`
	MountPath         string `json:"mountPath"`
	ImageSubPath      string `json:"imageSubPath,omitempty"`
	InitContainerName string `json:"initContainerName,omitempty"`
}

type StateVolume struct {
	Role           string `json:"role"`
	ClaimSuffix    string `json:"claimSuffix"`
	MountPath      string `json:"mountPath"`
	DefaultStorage string `json:"defaultStorage"`
}

type AssemblyCapabilities struct {
	Instructions bool `json:"instructions"`
	MCP          bool `json:"mcp"`
	Plugins      bool `json:"plugins"`
}

type Agent struct {
	ID                   string               `json:"id"`
	DisplayName          string               `json:"displayName"`
	ImageName            string               `json:"imageName"`
	Delivery             Delivery             `json:"delivery"`
	StateVolume          *StateVolume         `json:"stateVolume,omitempty"`
	AssemblyCapabilities AssemblyCapabilities `json:"assemblyCapabilities"`
	AllowAdopt           bool                 `json:"allowAdopt"`
}

type filePayload struct {
	Agents []Agent `json:"agents"`
}

// Manifest is an immutable, validated registry of resident agents.
type Manifest struct {
	agents          []Agent
	byID            map[string]Agent
	byProgramVolume map[string]Agent
	byInitContainer map[string]Agent
	byStateRole     map[string]Agent
}

//go:embed resident-agents.json
var embeddedManifest []byte

var defaultManifest = mustParse(embeddedManifest)

var (
	dns1123LabelRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	imageNameRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	claimSuffixRe  = regexp.MustCompile(`^-[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
)

var (
	reservedCommonRoles = map[string]struct{}{
		"workspace":      {},
		"paseo-home":     {},
		"worker-content": {},
	}
	reservedCommonMounts = map[string]struct{}{
		"/workspace":              {},
		"/root/.paseo":            {},
		"/var/lib/worker-content": {},
	}
	reservedCommonClaimSuffixes = map[string]struct{}{
		"-workspace":      {},
		"-paseo":          {},
		"-worker-content": {},
	}
)

func mustParse(raw []byte) Manifest {
	m, err := Parse(raw)
	if err != nil {
		panic("residentagents: invalid embedded manifest: " + err.Error())
	}
	return m
}

// Default returns the compiled static manifest.
func Default() Manifest { return defaultManifest }

// Parse decodes and validates a static resident agents JSON document.
func Parse(raw []byte) (Manifest, error) {
	var payload filePayload
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&payload); err != nil {
		return Manifest{}, fmt.Errorf("decode resident agents manifest: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err == nil {
		return Manifest{}, fmt.Errorf("decode resident agents manifest: trailing tokens")
	}
	return New(payload.Agents)
}

// New validates and constructs an immutable Manifest from agent entries.
func New(entries []Agent) (Manifest, error) {
	if len(entries) == 0 {
		return Manifest{}, fmt.Errorf("resident agents manifest must contain at least one agent")
	}
	m := Manifest{
		agents:          make([]Agent, 0, len(entries)),
		byID:            make(map[string]Agent, len(entries)),
		byProgramVolume: make(map[string]Agent, len(entries)),
		byInitContainer: make(map[string]Agent, len(entries)),
		byStateRole:     make(map[string]Agent, len(entries)),
	}
	imageNames := make(map[string]struct{}, len(entries))
	volumeNames := make(map[string]struct{}, len(entries)*2)
	claimSuffixes := make(map[string]struct{}, len(entries))
	mountPaths := make(map[string]struct{}, len(entries)*2)

	for _, entry := range entries {
		agent := cloneAgent(entry)
		if !validDNSLabel(agent.ID) {
			return Manifest{}, fmt.Errorf("invalid agent id %q", agent.ID)
		}
		if _, dup := m.byID[agent.ID]; dup {
			return Manifest{}, fmt.Errorf("duplicate agent id %q", agent.ID)
		}
		if strings.TrimSpace(agent.DisplayName) == "" {
			return Manifest{}, fmt.Errorf("agent %q displayName is required", agent.ID)
		}
		if !imageNameRe.MatchString(agent.ImageName) {
			return Manifest{}, fmt.Errorf("agent %q has invalid imageName %q", agent.ID, agent.ImageName)
		}
		if _, dup := imageNames[agent.ImageName]; dup {
			return Manifest{}, fmt.Errorf("duplicate imageName %q", agent.ImageName)
		}
		imageNames[agent.ImageName] = struct{}{}

		if !validDNSLabel(agent.Delivery.VolumeName) {
			return Manifest{}, fmt.Errorf("agent %q has invalid delivery.volumeName %q", agent.ID, agent.Delivery.VolumeName)
		}
		if _, reserved := reservedCommonRoles[agent.Delivery.VolumeName]; reserved {
			return Manifest{}, fmt.Errorf("agent %q delivery.volumeName %q conflicts with common volume", agent.ID, agent.Delivery.VolumeName)
		}
		if _, dup := volumeNames[agent.Delivery.VolumeName]; dup {
			return Manifest{}, fmt.Errorf("duplicate volume name %q", agent.Delivery.VolumeName)
		}
		volumeNames[agent.Delivery.VolumeName] = struct{}{}

		wantMount := "/opt/agents/" + agent.ID
		if agent.Delivery.MountPath != wantMount {
			return Manifest{}, fmt.Errorf("agent %q delivery.mountPath %q must equal %q", agent.ID, agent.Delivery.MountPath, wantMount)
		}
		if _, dup := mountPaths[agent.Delivery.MountPath]; dup {
			return Manifest{}, fmt.Errorf("duplicate mountPath %q", agent.Delivery.MountPath)
		}
		mountPaths[agent.Delivery.MountPath] = struct{}{}

		switch agent.Delivery.Mode {
		case DeliveryInitCopy:
			if !validDNSLabel(agent.Delivery.InitContainerName) {
				return Manifest{}, fmt.Errorf("agent %q init-copy requires valid delivery.initContainerName", agent.ID)
			}
			if agent.Delivery.ImageSubPath != "" {
				return Manifest{}, fmt.Errorf("agent %q init-copy must not set delivery.imageSubPath", agent.ID)
			}
		case DeliveryImageVolume:
			if !validRelativeSubPath(agent.Delivery.ImageSubPath) {
				return Manifest{}, fmt.Errorf("agent %q image-volume requires valid relative delivery.imageSubPath %q", agent.ID, agent.Delivery.ImageSubPath)
			}
			if agent.Delivery.InitContainerName != "" && !validDNSLabel(agent.Delivery.InitContainerName) {
				return Manifest{}, fmt.Errorf("agent %q has invalid delivery.initContainerName %q", agent.ID, agent.Delivery.InitContainerName)
			}
		default:
			return Manifest{}, fmt.Errorf("agent %q has unsupported delivery.mode %q", agent.ID, agent.Delivery.Mode)
		}
		if agent.Delivery.InitContainerName != "" {
			if _, dup := m.byInitContainer[agent.Delivery.InitContainerName]; dup {
				return Manifest{}, fmt.Errorf("duplicate delivery.initContainerName %q", agent.Delivery.InitContainerName)
			}
		}

		if sv := agent.StateVolume; sv != nil {
			if !validDNSLabel(sv.Role) {
				return Manifest{}, fmt.Errorf("agent %q has invalid stateVolume.role %q", agent.ID, sv.Role)
			}
			if _, reserved := reservedCommonRoles[sv.Role]; reserved {
				return Manifest{}, fmt.Errorf("agent %q stateVolume.role %q conflicts with common role", agent.ID, sv.Role)
			}
			if _, dup := volumeNames[sv.Role]; dup {
				return Manifest{}, fmt.Errorf("agent %q stateVolume.role %q conflicts with another volume/role", agent.ID, sv.Role)
			}
			volumeNames[sv.Role] = struct{}{}

			if !claimSuffixRe.MatchString(sv.ClaimSuffix) || len(sv.ClaimSuffix) > 63 {
				return Manifest{}, fmt.Errorf("agent %q has invalid stateVolume.claimSuffix %q", agent.ID, sv.ClaimSuffix)
			}
			if _, reserved := reservedCommonClaimSuffixes[sv.ClaimSuffix]; reserved {
				return Manifest{}, fmt.Errorf("agent %q stateVolume.claimSuffix %q conflicts with common PVC suffix", agent.ID, sv.ClaimSuffix)
			}
			if _, dup := claimSuffixes[sv.ClaimSuffix]; dup {
				return Manifest{}, fmt.Errorf("duplicate stateVolume.claimSuffix %q", sv.ClaimSuffix)
			}
			claimSuffixes[sv.ClaimSuffix] = struct{}{}

			if !validAbsoluteMountPath(sv.MountPath) {
				return Manifest{}, fmt.Errorf("agent %q has invalid stateVolume.mountPath %q", agent.ID, sv.MountPath)
			}
			if _, reserved := reservedCommonMounts[sv.MountPath]; reserved {
				return Manifest{}, fmt.Errorf("agent %q stateVolume.mountPath %q conflicts with common mount", agent.ID, sv.MountPath)
			}
			if _, dup := mountPaths[sv.MountPath]; dup {
				return Manifest{}, fmt.Errorf("duplicate mountPath %q", sv.MountPath)
			}
			mountPaths[sv.MountPath] = struct{}{}

			if strings.TrimSpace(sv.DefaultStorage) == "" {
				return Manifest{}, fmt.Errorf("agent %q stateVolume.defaultStorage is required", agent.ID)
			}
			m.byStateRole[sv.Role] = agent
		}

		m.agents = append(m.agents, agent)
		m.byID[agent.ID] = agent
		m.byProgramVolume[agent.Delivery.VolumeName] = agent
		if agent.Delivery.InitContainerName != "" {
			m.byInitContainer[agent.Delivery.InitContainerName] = agent
		}
	}
	return m, nil
}

func cloneAgent(a Agent) Agent {
	if a.StateVolume != nil {
		sv := *a.StateVolume
		a.StateVolume = &sv
	}
	return a
}

func validDNSLabel(s string) bool {
	return len(s) > 0 && len(s) <= 63 && dns1123LabelRe.MatchString(s)
}

func validRelativeSubPath(s string) bool {
	if s == "" || strings.HasPrefix(s, "/") || strings.Contains(s, "\\") {
		return false
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return path.Clean(s) == s
}

func validAbsoluteMountPath(s string) bool {
	if !strings.HasPrefix(s, "/") || s == "/" || strings.Contains(s, "\\") {
		return false
	}
	for _, seg := range strings.Split(s[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return path.Clean(s) == s
}

// Agents returns a copy of all registered agents in deterministic manifest order.
func (m Manifest) Agents() []Agent {
	out := make([]Agent, len(m.agents))
	for i, a := range m.agents {
		out[i] = cloneAgent(a)
	}
	return out
}

// IDs returns registered agent IDs in manifest order.
func (m Manifest) IDs() []string {
	out := make([]string, len(m.agents))
	for i, a := range m.agents {
		out[i] = a.ID
	}
	return out
}

func (m Manifest) Contains(id string) bool {
	_, ok := m.byID[id]
	return ok
}

func (m Manifest) Lookup(id string) (Agent, bool) {
	a, ok := m.byID[id]
	if !ok {
		return Agent{}, false
	}
	return cloneAgent(a), true
}

func (m Manifest) LookupByProgramVolume(name string) (Agent, bool) {
	a, ok := m.byProgramVolume[name]
	if !ok {
		return Agent{}, false
	}
	return cloneAgent(a), true
}

func (m Manifest) IsProgramVolume(name string) bool {
	_, ok := m.byProgramVolume[name]
	return ok
}

func (m Manifest) LookupByInitContainer(name string) (Agent, bool) {
	a, ok := m.byInitContainer[name]
	if !ok {
		return Agent{}, false
	}
	return cloneAgent(a), true
}

func (m Manifest) LookupByStateRole(role string) (Agent, bool) {
	a, ok := m.byStateRole[role]
	if !ok {
		return Agent{}, false
	}
	return cloneAgent(a), true
}

// Primary returns the first manifest agent present in selected.
func (m Manifest) Primary(selected map[string]struct{}) (string, bool) {
	for _, a := range m.agents {
		if _, ok := selected[a.ID]; ok {
			return a.ID, true
		}
	}
	return "", false
}

func (m Manifest) SupportsInstructions(id string) bool {
	a, ok := m.byID[id]
	return ok && a.AssemblyCapabilities.Instructions
}

func (m Manifest) SupportsMCP(id string) bool {
	a, ok := m.byID[id]
	return ok && a.AssemblyCapabilities.MCP
}

func (m Manifest) SupportsPlugins(id string) bool {
	a, ok := m.byID[id]
	return ok && a.AssemblyCapabilities.Plugins
}

func (m Manifest) InstructionIDs() []string {
	var out []string
	for _, a := range m.agents {
		if a.AssemblyCapabilities.Instructions {
			out = append(out, a.ID)
		}
	}
	return out
}

func (m Manifest) MCPIDs() []string {
	var out []string
	for _, a := range m.agents {
		if a.AssemblyCapabilities.MCP {
			out = append(out, a.ID)
		}
	}
	return out
}

func (m Manifest) PluginIDs() []string {
	var out []string
	for _, a := range m.agents {
		if a.AssemblyCapabilities.Plugins {
			out = append(out, a.ID)
		}
	}
	return out
}
