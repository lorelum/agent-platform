package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadExecutionCredential(t *testing.T) {
	const token = "execution-token-0123456789abcdef-0123456789"
	cases := []struct {
		name, token, caller, admin string
		ok                         bool
	}{
		{"unset", "", "", "", true},
		{"valid", token, "benchmark", "admin", true},
		{"token only", token, "", "admin", false},
		{"caller only", "", "benchmark", "admin", false},
		{"same as management token", token, "benchmark", token, false},
		{"short token", "short", "benchmark", "admin", false},
		{"invalid caller", token, "Bench Mark", "admin", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ca := filepath.Join(t.TempDir(), "ca")
			if err := os.WriteFile(ca, []byte("test-ca"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CONTROL_PLANE_K8S_API_URL", "https://example.invalid")
			t.Setenv("CONTROL_PLANE_K8S_TOKEN_FILE", ca)
			t.Setenv("CONTROL_PLANE_K8S_TOKEN", "")
			t.Setenv("CONTROL_PLANE_K8S_CA_FILE", ca)
			t.Setenv("CONTROL_PLANE_RUNTIME_TRANSPORT", "tcp")
			t.Setenv("CONTROL_PLANE_ADMISSION_NAMESPACE", "agent-admission")
			t.Setenv("CONTROL_PLANE_ENVIRONMENT_REGISTRIES", "ghcr.io/example/tasks/")
			t.Setenv("CONTROL_PLANE_GATEWAY_ADMIN_TOKEN", tc.admin)
			t.Setenv("CONTROL_PLANE_EXECUTION_CP_IMAGE", "ghcr.io/example/control-plane@sha256:"+strings.Repeat("a", 64))
			t.Setenv("CONTROL_PLANE_EXECUTION_TOKEN", tc.token)
			t.Setenv("CONTROL_PLANE_EXECUTION_CALLER_ID", tc.caller)
			t.Setenv("CONTROL_PLANE_TOKEN", tc.admin)
			c, err := Load()
			if (err == nil) != tc.ok {
				t.Fatalf("err=%v want ok=%v", err, tc.ok)
			}
			if err == nil && (c.ExecutionToken != tc.token || c.ExecutionCallerID != tc.caller) {
				t.Fatalf("%+v", c)
			}
		})
	}
}

func TestExecutionCPImageRequiredOnlyWhenEnabled(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	c.ExecutionCPImage = "variable:tag"
	if err := c.validate(); err != nil {
		t.Fatalf("disabled execution requires image: %v", err)
	}
	c.ExecutionToken = strings.Repeat("x", 32)
	c.ExecutionCallerID = "bench"
	for _, image := range []string{"", "repo:latest", "repo@sha256:abc", "ghcr.io/example/cp@sha512:" + strings.Repeat("a", 64)} {
		c.ExecutionCPImage = image
		if err := c.validate(); err == nil {
			t.Fatalf("accepted %q", image)
		}
	}
}
