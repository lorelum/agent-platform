package workerbridge

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func hasArgSeq(args []string, seq ...string) bool {
	if len(seq) == 0 || len(args) < len(seq) {
		return false
	}
	for i := 0; i <= len(args)-len(seq); i++ {
		if slices.Equal(args[i:i+len(seq)], seq) {
			return true
		}
	}
	return false
}

func TestIsolatedRunCommandMountLayout(t *testing.T) {
	ctx := t.Context()

	t.Run("split custom ImageVolume runner", func(t *testing.T) {
		cmd := isolatedRunCommandFor(ctx, bridgeBwrap, ompProgramDir, "/opt/agents/omp-custom/runner", "/var/lib/omp-state/run-1", "")
		if hasArgSeq(cmd.Args, "--ro-bind", "/opt/agents/omp", "/opt/agents/omp") {
			t.Fatalf("split layout must not ro-bind /opt/agents/omp as a single read-only mountpoint: %q", cmd.Args)
		}
		for _, want := range [][]string{
			{"--dir", "/opt/agents/omp"},
			{"--ro-bind", "/opt/agents/omp/bin", "/opt/agents/omp/bin"},
			{"--ro-bind", "/opt/agents/omp/node_modules", "/opt/agents/omp/node_modules"},
			{"--ro-bind", "/opt/agents/omp/package.json", "/opt/agents/omp/package.json"},
			{"--ro-bind", "/opt/agents/omp-custom/runner", "/opt/agents/omp/runner"},
			{"/opt/agents/omp/bin/bun", "run", "--no-env-file", "/opt/agents/omp/runner/run.ts", "/run/agent/history"},
		} {
			if !hasArgSeq(cmd.Args, want...) {
				t.Fatalf("missing expected bwrap args %q in %q", want, cmd.Args)
			}
		}
	})

	t.Run("legacy in-tree runner copy", func(t *testing.T) {
		cmd := isolatedRunCommandFor(ctx, bridgeBwrap, ompProgramDir, ompLegacyRunnerDir, "/var/lib/omp-state/run-1", "")
		if !hasArgSeq(cmd.Args, "--ro-bind", "/opt/agents/omp", "/opt/agents/omp") {
			t.Fatalf("legacy layout must keep --ro-bind /opt/agents/omp /opt/agents/omp: %q", cmd.Args)
		}
		if hasArgSeq(cmd.Args, "--dir", "/opt/agents/omp") {
			t.Fatalf("legacy layout should not use split --dir mount: %q", cmd.Args)
		}
	})
}

func TestIsolatedNativeToolCommandBindsResolvedRunner(t *testing.T) {
	ctx := t.Context()
	for _, runnerDir := range []string{"/opt/agents/omp-custom/runner", ompLegacyRunnerDir} {
		cmd := isolatedNativeToolCommandFor(ctx, bridgeBwrap, ompProgramDir, runnerDir, "/run/work", "grep")
		for _, want := range [][]string{
			{"--ro-bind", "/opt/agents/omp/bin/bun", "/opt/agents/omp/bin/bun"},
			{"--ro-bind", "/opt/agents/omp/node_modules", "/opt/agents/omp/node_modules"},
			{"--ro-bind", runnerDir, "/opt/agents/omp/runner"},
			{"--ro-bind", "/run/work", "/run/agent/work"},
			{"/opt/agents/omp/bin/bun", "run", "--no-env-file", "/opt/agents/omp/runner/native-tools.ts"},
		} {
			if !hasArgSeq(cmd.Args, want...) {
				t.Fatalf("runnerDir=%q missing expected bwrap args %q in %q", runnerDir, want, cmd.Args)
			}
		}
	}
}

func TestSplitOMPMountProjectionWithRealBwrap(t *testing.T) {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skipf("bwrap not installed: %v", err)
	}
	root := t.TempDir()
	ompDir := filepath.Join(root, "omp")
	runnerDir := filepath.Join(root, "omp-custom", "runner")
	for _, dir := range []string{
		filepath.Join(ompDir, "bin"),
		filepath.Join(ompDir, "node_modules", "pkg"),
		runnerDir,
	} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ompDir, "bin", "bun"), []byte("bun-stub\n"), 0555); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ompDir, "node_modules", "pkg", "index.js"), []byte("module.exports = 1;\n"), 0444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ompDir, "package.json"), []byte(`{"name":"omp"}`+"\n"), 0444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runnerDir, "run.ts"), []byte("console.log('ok');\n"), 0444); err != nil {
		t.Fatal(err)
	}
	// Make host directories read-only like kubelet ImageVolume mounts; restore permissions on cleanup.
	t.Cleanup(func() {
		_ = os.Chmod(ompDir, 0755)
		_ = os.Chmod(runnerDir, 0755)
	})
	if err := os.Chmod(ompDir, 0555); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(runnerDir, 0555); err != nil {
		t.Fatal(err)
	}

	args := append(namespaceArgs(),
		"--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp",
		"--ro-bind", "/usr", "/usr",
		"--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64",
		"--symlink", "usr/bin", "/bin",
		"--dir", ompProgramDir,
		"--ro-bind", filepath.Join(ompDir, "bin"), ompProgramDir+"/bin",
		"--ro-bind", filepath.Join(ompDir, "node_modules"), ompProgramDir+"/node_modules",
		"--ro-bind", filepath.Join(ompDir, "package.json"), ompProgramDir+"/package.json",
		"--ro-bind", runnerDir, ompLegacyRunnerDir,
		"--", "/bin/sh", "-c",
		"cat /opt/agents/omp/package.json /opt/agents/omp/runner/run.ts /opt/agents/omp/node_modules/pkg/index.js && (! touch /opt/agents/omp/runner/write-check 2>/dev/null)",
	)
	out, err := exec.CommandContext(t.Context(), bwrap, args...).CombinedOutput()
	if err != nil {
		if strings.Contains(string(out), "setting up uid map") || strings.Contains(string(out), "Operation not permitted") {
			t.Skipf("bwrap userns unavailable in this environment: %v (%s)", err, string(out))
		}
		t.Fatalf("bwrap split mount projection failed: %v\n%s", err, string(out))
	}
	got := string(out)
	for _, want := range []string{`{"name":"omp"}`, "console.log('ok');", "module.exports = 1;"} {
		if !strings.Contains(got, want) {
			t.Fatalf("bwrap output missing %q:\n%s", want, got)
		}
	}
}
