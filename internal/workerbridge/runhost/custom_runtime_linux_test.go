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
