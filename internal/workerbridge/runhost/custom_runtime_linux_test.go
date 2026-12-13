//go:build linux

package runhost

import (
	"os"
	"path/filepath"
	"testing"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
)

func TestCustomLookupRequiresAnExplicitHTTPSource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source.json")
	if _, digest, failure := customMCPSource(path, customruntime.MCPSourceID); digest != "" || failure != wire.MCPSourceUnavailable {
		t.Fatalf("missing source = %q, want %q", failure, wire.MCPSourceUnavailable)
	}
	for _, config := range []string{"", `{"command":"native-server"}`, `{"url":"file:///tmp/server"}`, `{"url":"https://example.invalid/","stdio":true}`} {
		if err := os.WriteFile(path, []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		if _, digest, failure := customMCPSource(path, customruntime.MCPSourceID); digest != "" || failure != wire.MCPSourceInvalid {
			t.Fatalf("invalid source = %q, want %q", failure, wire.MCPSourceInvalid)
		}
	}
}

func TestRuntimeSelectionKeepsLegacyAndSelectedScopes(t *testing.T) {
	inventory := customruntime.Inventory()
	manifest := wire.Manifest{
		RuntimeVersion: customruntime.Version, NativeTools: []string{"read"},
		Tools: []string{}, Skills: map[string]string{"handoff-summary": ""},
	}
	old := customruntime.LegacyInventory()
	if selectRuntime(&old, &manifest) || selectRuntime(nil, &manifest) {
		t.Fatal("a host without the v2 inventory admitted v2")
	}
	if !selectRuntime(&inventory, &manifest) {
		t.Fatal("v2 selection rejected")
	}
	if len(manifest.NativeTools) != 1 || manifest.NativeTools[0] != "read" ||
		len(manifest.Skills) != 1 || manifest.Skills["handoff-summary"] != inventory.Skills["handoff-summary"] ||
		len(manifest.Tools) != 0 || len(manifest.MCPTools) != 0 {
		t.Fatalf("installed capabilities escaped selection: %#v", manifest)
	}
	manifest.Skills["handoff-summary"] = "not installed"
	if selectRuntime(&inventory, &manifest) {
		t.Fatal("admitted caller-supplied skill text")
	}
	legacy := wire.Manifest{RuntimeVersion: customruntime.LegacyVersion, Tools: []string{}}
	if !selectRuntime(&inventory, &legacy) || len(legacy.NativeTools) != 0 || len(legacy.Skills) != 1 ||
		len(legacy.Tools) != 1 || legacy.Tools[0] != wire.ReportTool ||
		len(legacy.MCPTools) != 1 || legacy.MCPTools[0].ToolName != "lookup" {
		t.Fatalf("v1 capabilities changed: %#v", legacy)
	}
}

func TestExplicitNativeToolRequiresRunSelection(t *testing.T) {
	h := &Host{root: t.TempDir()}
	m := wire.Manifest{
		RuntimeVersion: customruntime.Version, Input: "/tool:read inspect notes",
		ConversationID: "11111111-1111-1111-1111-111111111111",
		PreviousRunID: "22222222-2222-2222-2222-222222222222",
	}
	if _, _, got := h.execute(t.Context(), h.root, m, &activeRun{}); got != wire.RunCommandNotSelected {
		t.Fatalf("unselected native tool: %s", got)
	}
	m.NativeTools = []string{"read"}
	// A selected tool reaches ordinary Run startup and fails on the missing predecessor.
	if _, _, got := h.execute(t.Context(), h.root, m, &activeRun{}); got != "history_unavailable" {
		t.Fatalf("selected native tool: %s", got)
	}
}

func TestResolveRunnerDirAndResidentCapabilities(t *testing.T) {
	root := t.TempDir()
	customDir := filepath.Join(root, "omp-custom", "runner")
	legacyDir := filepath.Join(root, "omp", "runner")

	// Absent: Run host stays disabled.
	if got, err := resolveRunnerDir(customDir, legacyDir); err != nil || got != "" {
		t.Fatalf("absent runner = (%q, %v), want (\"\", nil)", got, err)
	}

	// Legacy fallback when only /opt/agents/omp/runner/run.ts exists.
	if err := os.MkdirAll(legacyDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "run.ts"), []byte("// legacy\n"), 0444); err != nil {
		t.Fatal(err)
	}
	if got, err := resolveRunnerDir(customDir, legacyDir); err != nil || got != legacyDir {
		t.Fatalf("legacy runner = (%q, %v), want (%q, nil)", got, err, legacyDir)
	}

	// Split custom path takes precedence once /opt/agents/omp-custom/runner/run.ts exists.
	if err := os.MkdirAll(filepath.Join(customDir, "tools"), 0755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"run.ts":            "// custom\n",
		"save-report-v1":    "save_report/v1\n",
		"run-commands-v1":   "run_commands/v1\n",
		"run-commands-v2":   "run_commands/v2\n",
		"thinking-level-v1": "thinking_level/v1\n",
	} {
		if err := os.WriteFile(filepath.Join(customDir, name), []byte(content), 0444); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(customDir, "tools", "save-report.ts"), []byte("export {};\n"), 0444); err != nil {
		t.Fatal(err)
	}
	bundleRaw, err := os.ReadFile(filepath.Join("..", "..", "workercontract", "customruntime", "custom-runtime.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customDir, "custom-runtime.json"), bundleRaw, 0444); err != nil {
		t.Fatal(err)
	}
	got, err := resolveRunnerDir(customDir, legacyDir)
	if err != nil || got != customDir {
		t.Fatalf("preferred custom runner = (%q, %v), want (%q, nil)", got, err, customDir)
	}
	stateDir := t.TempDir()
	h, err := residentAt(t.Context(), "pod-uid-1", stateDir, got, nil, nil)
	if err != nil {
		t.Fatalf("residentAt custom runner: %v", err)
	}
	if !h.reportTool || !h.runCommands || !h.runCommandsV2 || !h.thinkingLevel || h.customBundle == nil || h.customBundle.Version != customruntime.Version {
		t.Fatalf("residentAt did not read capabilities from custom runner dir: report=%v cmd=%v cmdV2=%v thinking=%v bundle=%+v",
			h.reportTool, h.runCommands, h.runCommandsV2, h.thinkingLevel, h.customBundle)
	}
}
