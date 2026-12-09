//go:build linux

package runhost

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/customruntime"
)

// The bridge reads the optional per-Worker Secret. Neither the recipe nor the
// SDK bootstrap contains its URL or headers.
const customMCPFile = "/etc/worker-bridge/custom-mcp/source.json"

type customBundle struct {
	Version      string            `json:"version"`
	Skills       map[string]string `json:"skills"`
	Tools        []string          `json:"tools"`
	ToolPolicies map[string]string `json:"toolPolicies"`
	MCPTools     []wire.MCPToolRef `json:"mcpTools"`
}

func installedBundle(dir string) *customBundle {
	data, err := mcpReadBounded(filepath.Join(dir, "custom-runtime.json"), 32<<10)
	var b customBundle
	if err != nil || json.Unmarshal(data, &b) != nil || b.Version != customruntime.Version ||
		len(b.Skills) != 1 || strings.TrimSpace(b.Skills[customruntime.SkillName]) == "" ||
		!wire.ValidTools(b.Tools, b.ToolPolicies) || b.ToolPolicies[wire.ReportTool] != customruntime.ReportPolicy ||
		len(b.MCPTools) != 1 || b.MCPTools[0] != (wire.MCPToolRef{SourceID: customruntime.MCPSourceID, ToolName: customruntime.MCPToolName, Policy: customruntime.MCPPolicy}) {
		return nil
	}
	if tool, err := os.Stat(filepath.Join(dir, "tools", "save-report.ts")); err != nil || !tool.Mode().IsRegular() || tool.Size() == 0 {
		return nil
	}
	return &b
}

func (b *customBundle) apply(m *wire.Manifest) bool {
	if m.RuntimeVersion == "" {
		return true // legacy, entirely definition-owned
	}
	if b == nil || b.Version != m.RuntimeVersion || len(m.Tools) != 0 || len(m.ToolPolicies) != 0 || len(m.Skills) != 0 || len(m.MCPTools) != 0 {
		return false
	}
	m.Tools, m.ToolPolicies, m.Skills, m.MCPTools = b.Tools, b.ToolPolicies, b.Skills, b.MCPTools
	return true
}

func customMCPSource(path string) (mcp.Source, string, string) {
	raw, err := mcpReadBounded(path, 32<<10)
	var config struct {
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
	}
	if err != nil {
		return mcp.Source{}, "", wire.MCPSourceUnavailable
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&config) != nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		return mcp.Source{}, "", wire.MCPSourceUnavailable
	}
	u, err := url.Parse(config.URL)
	if err != nil || u.User != nil || u.Hostname() == "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return mcp.Source{}, "", wire.MCPSourceUnavailable
	}
	digest := sha256.Sum256(raw)
	return mcp.Source{ID: customruntime.MCPSourceID, Enabled: true, Transport: "http", URL: config.URL, Headers: config.Headers}, hex.EncodeToString(digest[:]), ""
}
