package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func randomTestToken(t *testing.T) string {
	t.Helper()
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return "sbx_" + hex.EncodeToString(b[:])
}

func setValidSandboxEnv(t *testing.T) (callerToken string) {
	t.Helper()
	setKubernetesEnv(t)
	callerToken = randomTestToken(t)
	callersRaw, err := json.Marshal([]map[string]any{
		{
			"callerId":  "caller-bench-a",
			"tokens":    []string{callerToken},
			"maxActive": 4,
			"maxQueued": 16,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	templatesRaw, err := json.Marshal([]map[string]any{
		{
			"name":              "ubuntu-node-offline",
			"platform":          "linux/amd64",
			"imageDigest":       "registry.example.internal/sandbox/ubuntu-node@sha256:1111111111111111111111111111111111111111111111111111111111111111",
			"daemonImageDigest": "registry.example.internal/ap/ap-sandbox-daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222",
			"uid":               1000,
			"gid":               1000,
			"defaultWorkdir":    "/work/workspace",
			"defaultEnv":        map[string]string{"LANG": "C.UTF-8"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONTROL_PLANE_SANDBOX_ENABLED", "true")
	t.Setenv("CONTROL_PLANE_SANDBOX_CALLERS_JSON", string(callersRaw))
	t.Setenv("CONTROL_PLANE_SANDBOX_TEMPLATES_JSON", string(templatesRaw))
	return callerToken
}

func TestLoadSandboxDisabledByDefault(t *testing.T) {
	clearK8sEnv(t)
	t.Setenv("CONTROL_PLANE_SANDBOX_ENABLED", "")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if cfg.SandboxEnabled {
		t.Fatal("SandboxEnabled must default to false")
	}
}

func TestLoadSandboxValidAndZeroActiveAllowed(t *testing.T) {
	tok1 := setValidSandboxEnv(t)
	tok2 := randomTestToken(t)
	tok3 := randomTestToken(t)
	callersRaw, _ := json.Marshal([]map[string]any{
		{"callerId": "caller-a", "tokens": []string{tok1, tok2}, "maxActive": 2, "maxQueued": 8},
		{"callerId": "caller-blocked", "tokens": []string{tok3}, "maxActive": 0, "maxQueued": 0},
	})
	t.Setenv("CONTROL_PLANE_SANDBOX_CALLERS_JSON", string(callersRaw))
	// Pure Sandbox mode must not require gateway admin token, execution token, or admission namespace.
	t.Setenv("CONTROL_PLANE_GATEWAY_ADMIN_TOKEN", "")
	t.Setenv("CONTROL_PLANE_EXECUTION_TOKEN", "")
	t.Setenv("CONTROL_PLANE_EXECUTION_CALLER_ID", "")
	t.Setenv("CONTROL_PLANE_ADMISSION_NAMESPACE", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("valid sandbox config rejected: %v", err)
	}
	if !cfg.SandboxEnabled || len(cfg.SandboxCallers) != 2 || len(cfg.SandboxTemplates) != 1 {
		t.Fatalf("unexpected sandbox config: %+v", cfg)
	}
	if cfg.SandboxServerCASecret != DefaultSandboxServerCASecret || cfg.SandboxClientSecret != DefaultSandboxClientSecret {
		t.Fatalf("unexpected TLS secret defaults: %q %q", cfg.SandboxServerCASecret, cfg.SandboxClientSecret)
	}
}

func TestLoadSandboxRejectsInvalidAndNeverEchoesSecrets(t *testing.T) {
	t.Run("requires K8s", func(t *testing.T) {
		setValidSandboxEnv(t)
		clearK8sEnv(t)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "Kubernetes") {
			t.Fatalf("expected K8s error, got %v", err)
		}
	})

	t.Run("namespace isolation against fixed ap-sandbox", func(t *testing.T) {
		setValidSandboxEnv(t)
		t.Setenv("CONTROL_PLANE_K8S_NAMESPACE", SandboxExecutionNamespace)
		if _, err := Load(); err == nil {
			t.Fatal("CP namespace equal to fixed ap-sandbox must be rejected")
		}
		setValidSandboxEnv(t)
		t.Setenv("CONTROL_PLANE_ADMISSION_NAMESPACE", SandboxExecutionNamespace)
		t.Setenv("CONTROL_PLANE_ENVIRONMENT_REGISTRIES", "registry.example.internal/tasks/")
		if _, err := Load(); err == nil {
			t.Fatal("admission namespace equal to fixed ap-sandbox must be rejected")
		}
	})

	t.Run("caller secret reuse, duplicates, ambiguity, and redaction", func(t *testing.T) {
		sharedSecret := randomTestToken(t)

		// Reuse management token
		setValidSandboxEnv(t)
		t.Setenv("CONTROL_PLANE_TOKEN", sharedSecret)
		raw, _ := json.Marshal([]map[string]any{{"callerId": "caller-a", "tokens": []string{sharedSecret}, "maxActive": 1, "maxQueued": 1}})
		t.Setenv("CONTROL_PLANE_SANDBOX_CALLERS_JSON", string(raw))
		err := func() error { _, err := Load(); return err }()
		if err == nil || strings.Contains(err.Error(), sharedSecret) {
			t.Fatalf("reuse of APIToken must fail without echoing secret: %v", err)
		}

		// Reuse legacy execution token
		setValidSandboxEnv(t)
		t.Setenv("CONTROL_PLANE_TOKEN", randomTestToken(t))
		t.Setenv("CONTROL_PLANE_GATEWAY_ADMIN_TOKEN", randomTestToken(t))
		t.Setenv("CONTROL_PLANE_ADMISSION_NAMESPACE", "ap-admission")
		t.Setenv("CONTROL_PLANE_ENVIRONMENT_REGISTRIES", "registry.example.internal/tasks/")
		t.Setenv("CONTROL_PLANE_EXECUTION_CP_IMAGE", "registry.example.internal/ap/cp@sha256:3333333333333333333333333333333333333333333333333333333333333333")
		t.Setenv("CONTROL_PLANE_EXECUTION_CALLER_ID", "legacy-caller")
		t.Setenv("CONTROL_PLANE_EXECUTION_TOKEN", sharedSecret)
		t.Setenv("CONTROL_PLANE_SANDBOX_CALLERS_JSON", string(raw))
		err = func() error { _, err := Load(); return err }()
		if err == nil || strings.Contains(err.Error(), sharedSecret) {
			t.Fatalf("reuse of ExecutionToken must fail without echoing secret: %v", err)
		}

		// Duplicate token across callers
		setValidSandboxEnv(t)
		dupRaw, _ := json.Marshal([]map[string]any{
			{"callerId": "caller-a", "tokens": []string{sharedSecret}, "maxActive": 1, "maxQueued": 1},
			{"callerId": "caller-b", "tokens": []string{sharedSecret}, "maxActive": 1, "maxQueued": 1},
		})
		t.Setenv("CONTROL_PLANE_SANDBOX_CALLERS_JSON", string(dupRaw))
		err = func() error { _, err := Load(); return err }()
		if err == nil || strings.Contains(err.Error(), sharedSecret) {
			t.Fatalf("duplicate token must fail without echoing secret: %v", err)
		}

		// Duplicate callerId
		setValidSandboxEnv(t)
		dupIDRaw, _ := json.Marshal([]map[string]any{
			{"callerId": "caller-a", "tokens": []string{randomTestToken(t)}, "maxActive": 1, "maxQueued": 1},
			{"callerId": "caller-a", "tokens": []string{randomTestToken(t)}, "maxActive": 1, "maxQueued": 1},
		})
		t.Setenv("CONTROL_PLANE_SANDBOX_CALLERS_JSON", string(dupIDRaw))
		if _, err := Load(); err == nil {
			t.Fatal("duplicate callerId must be rejected")
		}

		// Missing explicit maxActive (ambiguity rejected)
		setValidSandboxEnv(t)
		missingCapRaw, _ := json.Marshal([]map[string]any{
			{"callerId": "caller-a", "tokens": []string{sharedSecret}, "maxQueued": 1},
		})
		t.Setenv("CONTROL_PLANE_SANDBOX_CALLERS_JSON", string(missingCapRaw))
		if _, err := Load(); err == nil {
			t.Fatal("omitted maxActive must be rejected")
		}

		// Unknown field in caller JSON (never echo secret)
		setValidSandboxEnv(t)
		t.Setenv("CONTROL_PLANE_SANDBOX_CALLERS_JSON", `[{"callerId":"caller-a","token":"`+sharedSecret+`","maxActive":1,"maxQueued":1}]`)
		err = func() error { _, err := Load(); return err }()
		if err == nil || strings.Contains(err.Error(), sharedSecret) {
			t.Fatalf("unknown field in callers JSON must fail without echoing secret: %v", err)
		}
	})

	t.Run("template pinned digest, non-root, platform, env restrictions", func(t *testing.T) {
		badTemplates := []map[string]any{
			{
				"name": "tag-only", "imageDigest": "registry.example.internal/sandbox/ubuntu:latest",
				"daemonImageDigest": "registry.example.internal/ap/daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222",
				"uid":               1000, "gid": 1000,
			},
			{
				"name": "root-uid", "imageDigest": "registry.example.internal/sandbox/ubuntu@sha256:1111111111111111111111111111111111111111111111111111111111111111",
				"daemonImageDigest": "registry.example.internal/ap/daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222",
				"uid":               0, "gid": 1000,
			},
			{
				"name": "wrong-arch", "platform": "linux/arm64",
				"imageDigest":       "registry.example.internal/sandbox/ubuntu@sha256:1111111111111111111111111111111111111111111111111111111111111111",
				"daemonImageDigest": "registry.example.internal/ap/daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222",
				"uid":               1000, "gid": 1000,
			},
			{
				"name":              "reserved-env",
				"imageDigest":       "registry.example.internal/sandbox/ubuntu@sha256:1111111111111111111111111111111111111111111111111111111111111111",
				"daemonImageDigest": "registry.example.internal/ap/daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222",
				"uid":               1000, "gid": 1000,
				"defaultEnv": map[string]string{"AP_DAEMON_SANDBOX_ID": "forged"},
			},
			{
				"name":              "oversized-env-over-32kib",
				"imageDigest":       "registry.example.internal/sandbox/ubuntu@sha256:1111111111111111111111111111111111111111111111111111111111111111",
				"daemonImageDigest": "registry.example.internal/ap/daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222",
				"uid":               1000, "gid": 1000,
				"defaultEnv": map[string]string{"BIG": strings.Repeat("A", (32<<10)+1)},
			},
		}
		for _, tmpl := range badTemplates {
			setValidSandboxEnv(t)
			raw, _ := json.Marshal([]map[string]any{tmpl})
			t.Setenv("CONTROL_PLANE_SANDBOX_TEMPLATES_JSON", string(raw))
			if _, err := Load(); err == nil {
				t.Fatalf("template %v should be rejected", tmpl["name"])
			}
		}
	})
}
