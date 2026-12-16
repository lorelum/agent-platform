//go:build linux

package runhost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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
		len(manifest.Skills) != 1 || manifest.Skills["handoff-summary"] != customruntime.SkillDirMarker("handoff-summary") ||
		len(manifest.Tools) != 0 || len(manifest.MCPTools) != 0 {
		t.Fatalf("installed capabilities escaped selection: %#v", manifest)
	}
	manifest.Skills["handoff-summary"] = "Summarize the supplied handoff notes. Identify completed work, open questions, and the next owner's first action."
	if !selectRuntime(&inventory, &manifest) || manifest.Skills["handoff-summary"] != customruntime.SkillDirMarker("handoff-summary") {
		t.Fatalf("legacy v2 inline skill body was not accepted and normalized: %#v", manifest.Skills)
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
	// Fail-closed: missing packaged skills/<dir>/SKILL.md keeps customBundle nil.
	if b := installedBundle(customDir); b != nil {
		t.Fatalf("installedBundle succeeded without packaged skill directories: %+v", b)
	}
	for _, skillDir := range customruntime.Inventory().SkillDirs {
		dir := filepath.Join(customDir, "skills", skillDir)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# "+skillDir+"\n"), 0444); err != nil {
			t.Fatal(err)
		}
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
	req := httptest.NewRequest(http.MethodHead, wire.Path+"00000000-0000-0000-0000-000000000000", nil)
	req.Header.Set(wire.PodHeader, "pod-uid-1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent || rec.Header().Get(wire.SkillDirsCapability) != "1" {
		t.Fatalf("HEAD did not advertise %s=1: status=%d header=%q", wire.SkillDirsCapability, rec.Code, rec.Header().Get(wire.SkillDirsCapability))
	}
	if got := failureCode("skill_directory_unavailable"); got != "skill_directory_unavailable" {
		t.Fatalf("failureCode(skill_directory_unavailable) = %q", got)
	}
}

func TestSkillDirBootstrapAndMounts(t *testing.T) {
	assetDir := t.TempDir()
	for _, skillDir := range customruntime.Inventory().SkillDirs {
		dir := filepath.Join(assetDir, "skills", skillDir)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# "+skillDir+"\n"), 0444); err != nil {
			t.Fatal(err)
		}
	}
	inv := customruntime.Inventory()
	bootstrapOut := filepath.Join(t.TempDir(), "bootstrap.json")
	var seenMounts []SkillMount
	h := &Host{
		root:         t.TempDir(),
		assetDir:     assetDir,
		customBundle: &inv,
		command: func(ctx context.Context, _, _ string) *exec.Cmd {
			seenMounts = SkillMountsFromContext(ctx)
			cmd := exec.CommandContext(ctx, "sh", "-c", `read -r line; printf '%s' "$line" > "$BOOTSTRAP_OUT"; echo '{"type":"ready"}'; read -r inp; echo '{"type":"succeeded","report":"ok"}'`)
			cmd.Env = append(os.Environ(), "BOOTSTRAP_OUT="+bootstrapOut)
			return cmd
		},
	}
	m := wire.Manifest{
		ConversationID:     "00000000-0000-0000-0000-000000000001",
		RunID:              "00000000-0000-0000-0000-000000000010",
		DefinitionID:       "prof",
		Revision:           1,
		ContentID:          "sha256:abc",
		Model:              "offline/model",
		SystemInstructions: "Use skill.",
		Input:              "/skill:daily-report summarize",
		Tools:              []string{},
		NativeTools:        []string{"read"},
		Skills:             map[string]string{"daily-report": customruntime.SkillDirMarker("daily-report")},
		RuntimeVersion:     customruntime.Version,
		Mode:               wire.Interactive,
	}
	runDir := filepath.Join(h.root, m.RunID)
	if err := os.MkdirAll(runDir, 0700); err != nil {
		t.Fatal(err)
	}
	status, report, failure := h.execute(t.Context(), runDir, m, &activeRun{record: record{Observation: wire.Observation{RunID: m.RunID}}})
	if status != wire.Succeeded || report != "ok" || failure != "" {
		t.Fatalf("execute = (%s, %q, %q), want succeeded", status, report, failure)
	}
	if len(seenMounts) != 1 || seenMounts[0].Directory != "daily-report" || seenMounts[0].HostPath != filepath.Join(assetDir, "skills", "daily-report") {
		t.Fatalf("unexpected mounts: %+v", seenMounts)
	}
	raw, err := os.ReadFile(bootstrapOut)
	if err != nil {
		t.Fatal(err)
	}
	var boot map[string]any
	if err := json.Unmarshal(raw, &boot); err != nil {
		t.Fatal(err)
	}
	if _, hasInline := boot["skills"]; hasInline {
		t.Fatalf("directory skills should not remain in bootstrap.skills: %v", boot)
	}
	dirs, _ := boot["skillDirs"].([]any)
	if len(dirs) != 1 || dirs[0] != "daily-report" {
		t.Fatalf("expected bootstrap.skillDirs=[daily-report], got %v", boot["skillDirs"])
	}
}
