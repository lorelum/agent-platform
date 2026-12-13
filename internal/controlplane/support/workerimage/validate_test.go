package workerimage

import (
	"strings"
	"testing"
)

func TestValidate(t *testing.T) {
	valid := []string{"ghcr.io/example/codex-worker", "registry.internal:5000/agent-platform/codex_worker", "codex-worker"}
	for _, repo := range valid {
		if err := Validate(repo, "baseline-v2.15"); err != nil {
			t.Errorf("%q: %v", repo, err)
		}
	}
	invalid := []string{"", "user:pass@host/worker", "host/worker@sha256:deadbeef", "host/worker:latest", "worker:latest", "host:5000", "https://host/worker", "host/worker\n", "host/worker\r", "host/worker\u00a0", "host//worker", "host/../worker", "host/worker?x=1"}
	for _, repo := range invalid {
		if err := Validate(repo, "baseline-v2.15"); err == nil {
			t.Errorf("%q accepted", repo)
		}
	}
	for _, tag := range []string{"", "latest", "baseline-v2", "sha256:abc", "baseline-v2.15-beta"} {
		if err := Validate("host/worker", tag); err == nil {
			t.Errorf("tag %q accepted", tag)
		}
	}
}

func TestValidateRejectsCredentialWithoutEcho(t *testing.T) {
	err := Validate("user:supersecret@registry.internal/worker", "baseline-v2.15")
	if err == nil || strings.Contains(err.Error(), "supersecret") {
		t.Fatalf("credential accepted or echoed in error: %v", err)
	}
}

func TestValidateFramework(t *testing.T) {
	for _, f := range []string{"codex", "pi", "a-", "a", strings.Repeat("a", 63)} {
		if err := ValidateFramework(f); err != nil {
			t.Errorf("%q: %v", f, err)
		}
	}
	for _, f := range []string{"", "Codex", "1pi", "pi_foo", "pi/foo", "a\n", strings.Repeat("a", 64)} {
		if err := ValidateFramework(f); err == nil {
			t.Errorf("%q accepted", f)
		}
	}
}
