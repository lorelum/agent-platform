package k8s

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Linux runs the rendered startup script directly. Other hosts can opt into a
// local Linux image with CODEX_INIT_TEST_IMAGE (no pull or host HOME mounts).
func TestCodexConfigInitializationShell(t *testing.T) {
	image := os.Getenv("CODEX_INIT_TEST_IMAGE")
	if runtime.GOOS != "linux" && image == "" {
		t.Skip("requires Linux or CODEX_INIT_TEST_IMAGE for Docker Linux shell execution")
	}
	bundle, err := renderWorker(testSpec())
	if err != nil {
		t.Fatal(err)
	}
	// Relocate only filesystem roots; keep the rendered initialization logic intact.
	startup := strings.NewReplacer(
		"/root/.codex", "${TEST_ROOT}/codex",
		"/root/.paseo", "${TEST_ROOT}/paseo",
		"/etc/codex-config", "${TEST_ROOT}/template",
	).Replace(bundle.Deployment.Spec.Template.Spec.Containers[0].Args[0])
	cases := []struct{ name, setup, check string }{
		{"regular_file", `printf user > "$config"`, `[ ! -L "$config" ] && [ "$(cat "$config")" = user ]`},
		{"user_absolute_link", `printf user > "$TEST_ROOT/user.toml"; ln -s "$TEST_ROOT/user.toml" "$config"`, `[ -L "$config" ] && [ "$(readlink "$config")" = "$TEST_ROOT/user.toml" ] && [ "$(cat "$TEST_ROOT/user.toml")" = user ]`},
		{"user_relative_link", `printf user > "$TEST_ROOT/user.toml"; ln -s ../user.toml "$config"`, `[ -L "$config" ] && [ "$(readlink "$config")" = ../user.toml ] && [ "$(cat "$TEST_ROOT/user.toml")" = user ]`},
		{"user_dangling_link", `ln -s ../missing.toml "$config"`, `[ -L "$config" ] && [ "$(readlink "$config")" = ../missing.toml ] && [ ! -e "$TEST_ROOT/missing.toml" ]`},
		{"other_projected_link", `printf user > "$TEST_ROOT/template/other.toml"; ln -s "$TEST_ROOT/template/other.toml" "$config"`, `[ -L "$config" ] && [ "$(readlink "$config")" = "$TEST_ROOT/template/other.toml" ] && [ "$(cat "$TEST_ROOT/template/other.toml")" = user ]`},
		{"legacy_platform_link", `ln -s "$TEST_ROOT/template/config.toml" "$config"`, `[ ! -L "$config" ] && [ "$(cat "$config")" = default ]`},
		{"first_initialization", `:`, `[ ! -L "$config" ] && [ "$(cat "$config")" = default ]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Only supervisord is stubbed: execute all initialization, without starting daemons.
			script := `set -eu
export TEST_ROOT=$(mktemp -d)
trap 'rm -rf "$TEST_ROOT"' EXIT
mkdir -p "$TEST_ROOT/codex" "$TEST_ROOT/paseo" "$TEST_ROOT/template" "$TEST_ROOT/bin"
printf '#!/bin/sh\nexit 0\n' > "$TEST_ROOT/bin/supervisord"
chmod +x "$TEST_ROOT/bin/supervisord"
export PATH="$TEST_ROOT/bin:$PATH"
printf default > "$TEST_ROOT/template/config.toml"
config="$TEST_ROOT/codex/config.toml"
cat > "$TEST_ROOT/startup.sh" <<'STARTUP'
` + startup + "\nSTARTUP\n" + tc.setup + `
sh "$TEST_ROOT/startup.sh"
` + tc.check + ` || { echo 'first startup changed config unexpectedly'; exit 1; }
[ "$(cat "$TEST_ROOT/template/config.toml")" = default ]
# A changed platform template must not affect the preserved entry on restart.
printf updated > "$TEST_ROOT/template/config.toml"
sh "$TEST_ROOT/startup.sh"
` + tc.check + ` || { echo 'repeat startup changed config unexpectedly'; exit 1; }
[ "$(cat "$TEST_ROOT/template/config.toml")" = updated ]
if [ ! -L "$config" ]; then
  printf user-change > "$config"
  sh "$TEST_ROOT/startup.sh"
  [ "$(cat "$config")" = user-change ]
  [ "$(cat "$TEST_ROOT/template/config.toml")" = updated ]
fi
`
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			var cmd *exec.Cmd
			if image != "" {
				cmd = exec.CommandContext(ctx, "docker", "run", "--rm", "--pull=never", "-i", "--network=none", "--entrypoint", "/bin/sh", image, "-s")
			} else {
				cmd = exec.CommandContext(ctx, "/bin/sh", "-s")
			}
			cmd.Stdin = strings.NewReader(script)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("Linux startup: %v\n%s", err, out)
			}
		})
	}
}
