//go:build linux

package runhost

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
	"github.com/lorelum/agent-platform/internal/workercontract/mcpprojection"
)

// The bridge reads the optional private MCP projection. Neither the recipe nor the
// SDK bootstrap contains its URL or headers.
const customMCPFile = "/etc/worker-bridge/custom-mcp/source.json"

type customBundle = customruntime.Bundle

func installedBundle(dir string) *customBundle {
	data, err := mcpReadBounded(filepath.Join(dir, "custom-runtime.json"), 32<<10)
	if err != nil {
		return nil
	}
	b, err := customruntime.ParseInstalled(data)
	if err != nil {
		return nil
	}
	if tool, err := os.Stat(filepath.Join(dir, "tools", "save-report.ts")); err != nil || !tool.Mode().IsRegular() || tool.Size() == 0 {
		return nil
	}
	for _, skillDir := range b.SkillDirs {
		if !wire.ValidSkillName(skillDir) {
			return nil
		}
		info, err := os.Stat(filepath.Join(dir, "skills", skillDir, "SKILL.md"))
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return nil
		}
	}
	return &b
}

func selectRuntime(b *customBundle, m *wire.Manifest) bool {
	switch m.RuntimeVersion {
	case "":
		return len(m.NativeTools) == 0
	case customruntime.LegacyVersion:
		if b == nil || len(m.NativeTools) != 0 || len(m.Tools) != 0 || len(m.ToolPolicies) != 0 || len(m.Skills) != 0 || len(m.MCPTools) != 0 {
			return false
		}
		legacy := customruntime.LegacyInventory()
		m.Tools, m.ToolPolicies, m.Skills, m.MCPTools = legacy.Tools, legacy.ToolPolicies, legacy.Skills, legacy.MCPTools
		return true
	case customruntime.Version:
		if b == nil || b.Version != m.RuntimeVersion || !b.Allows(*m) {
			return false
		}
		if len(m.Skills) != 0 {
			skills := make(map[string]string, len(m.Skills))
			for name := range m.Skills {
				if b.HasSkillDir(name) {
					skills[name] = customruntime.SkillDirMarker(name)
				} else {
					skills[name] = b.Skills[name]
				}
			}
			m.Skills = skills
		}
		return true
	default:
		return false
	}
}

type managedSource struct {
	URL string `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
	Transport string `json:"transport,omitempty"`
}

func customMCPSource(path, id string) (mcpprojection.Source, string, string) {
	raw, err := mcpReadBounded(path, 32<<10)
	if errors.Is(err, os.ErrNotExist) {
		return mcpprojection.Source{}, "", wire.MCPSourceUnavailable
	}
	if err != nil {
		return mcpprojection.Source{}, "", wire.MCPSourceInvalid
	}
	var config struct {
		managedSource
		Sources map[string]managedSource `json:"sources"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&config) != nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		return mcpprojection.Source{}, "", wire.MCPSourceInvalid
	}
	source := config.managedSource
	if config.Sources != nil {
		if source.URL != "" || source.Headers != nil || source.Transport != "" {
			return mcpprojection.Source{}, "", wire.MCPSourceInvalid
		}
		var ok bool
		source, ok = config.Sources[id]
		if !ok {
			return mcpprojection.Source{}, "", wire.MCPSourceUnavailable
		}
	}
	if source.Transport != "" && source.Transport != "http" {
		return mcpprojection.Source{}, "", wire.UnsupportedTransport
	}
	u, err := url.Parse(source.URL)
	if err != nil || u.User != nil || u.Hostname() == "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return mcpprojection.Source{}, "", wire.MCPSourceInvalid
	}
	if config.Sources == nil && id != customruntime.MCPSourceID {
		return mcpprojection.Source{}, "", wire.MCPSourceUnavailable
	}
	selected, _ := json.Marshal(source)
	digest := sha256.Sum256(selected)
	return mcpprojection.Source{ID: id, Enabled: true, Transport: "http", URL: source.URL, Headers: source.Headers}, hex.EncodeToString(digest[:]), ""
}
