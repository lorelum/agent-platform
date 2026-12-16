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

func TestRuntimeSelectionEnforcesInstalledV2Scope(t *testing.T) {
	inventory := customruntime.Inventory()
	manifest := wire.Manifest{
		RuntimeVersion: customruntime.Version, NativeTools: []string{"read"},
		Tools: []string{}, Skills: map[string]string{"handoff-summary": ""},
	}
	if selectRuntime(nil, &manifest) {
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
	retired := wire.Manifest{RuntimeVersion: "ap-custom/v1", Tools: []string{}}
	if selectRuntime(&inventory, &retired) {
		t.Fatalf("retired v1 manifest admitted: %#v", retired)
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

	// Absent: Run host stays disabled.
	if got, err := resolveRunnerDir(customDir); err != nil || got != "" {
		t.Fatalf("absent runner = (%q, %v), want (\"\", nil)", got, err)
	}

	if err := os.MkdirAll(filepath.Join(customDir, "tools"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customDir, "run.ts"), []byte("// custom\n"), 0444); err != nil {
		t.Fatal(err)
	}
	got, err := resolveRunnerDir(customDir)
	if err != nil || got != customDir {
		t.Fatalf("custom runner = (%q, %v), want (%q, nil)", got, err, customDir)
	}
	bundleRaw, err := os.ReadFile(filepath.Join("..", "..", "workercontract", "customruntime", "custom-runtime.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customDir, "custom-runtime.json"), bundleRaw, 0444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customDir, "tools", "save-report.ts"), []byte("export {};\n"), 0444); err != nil {
		t.Fatal(err)
	}
	// Missing native-tools.ts must fail closed without advertising v2 capabilities.
	incomplete, err := residentAt(t.Context(), "pod-uid-1", t.TempDir(), got, nil, nil)
	if err != nil {
		t.Fatalf("residentAt incomplete runner: %v", err)
	}
	if incomplete.supportsCustomRuntime() {
		t.Fatal("incomplete asset dir without native-tools.ts enabled custom runtime")
	}

	if err := os.WriteFile(filepath.Join(customDir, "native-tools.ts"), []byte("export {};\n"), 0444); err != nil {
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
	h, err := residentAt(t.Context(), "pod-uid-1", t.TempDir(), got, nil, nil)
	if err != nil {
		t.Fatalf("residentAt custom runner: %v", err)
	}
	if !h.supportsCustomRuntime() {
		t.Fatalf("residentAt did not load custom bundle from %s: %+v", got, h.customBundle)
	}
	req := httptest.NewRequest(http.MethodHead, wire.Path+"00000000-0000-0000-0000-000000000000", nil)
	req.Header.Set(wire.PodHeader, "pod-uid-1")
	out := httptest.NewRecorder()
	h.ServeHTTP(out, req)
	if out.Code != http.StatusNoContent ||
		out.Header().Get("X-AP-Agent-Conversations") != "1" ||
		out.Header().Get(wire.ReportCapability) != "1" ||
		out.Header().Get(wire.RunCommandsV2Capability) != "1" ||
		out.Header().Get(wire.ThinkingLevelCapability) != "1" ||
		out.Header().Get(wire.CustomRuntimeCapability) != customruntime.Version ||
		out.Header().Get(wire.PolicyOverridesCapability) != "1" ||
		out.Header().Get(wire.SkillDirsCapability) != "1" {
		t.Fatalf("unexpected HEAD capabilities from verified bundle: %d %v", out.Code, out.Header())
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
