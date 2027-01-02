package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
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
	t.Setenv("CONTROL_PLANE_SANDBOX_ENABLED", "true")
	t.Setenv("CONTROL_PLANE_SANDBOX_INTERNET_ENABLED", "")
	t.Setenv("CONTROL_PLANE_SANDBOX_CALLERS_JSON", string(callersRaw))
	return callerToken
}

func TestLoadSandboxTimeLimits(t *testing.T) {
	setValidSandboxEnv(t)
	for _, tc := range []struct {
		ttl, exec         string
		wantTTL, wantExec int
	}{
		{"", "", 7200, 3600},
		{"1800", "600", 1800, 600},
		{"1800", "300", 1800, 300},
		{"1800", "1800", 1800, 1800},
		{"28800", "25200", 28800, 25200},
		{"7200", "7200", 7200, 7200},
		{"1799", "300", 0, 0},
		{"1800", "299", 0, 0},
		{"1800", "1801", 0, 0},
		{"7200", "7201", 0, 0},
		{"28801", "", 0, 0},
		{"28800", "25201", 0, 0},
		{"0", "0", 0, 0},
	} {
		t.Setenv("CONTROL_PLANE_SANDBOX_MAX_TTL_SECONDS", tc.ttl)
		t.Setenv("CONTROL_PLANE_SANDBOX_MAX_EXEC_TIMEOUT_SECONDS", tc.exec)
		cfg, err := Load()
		if tc.wantTTL == 0 {
			if err == nil {
				t.Errorf("accepted invalid limits %+v", tc)
			}
		} else if err != nil || cfg.SandboxTimeLimits.MaxTTLSeconds != tc.wantTTL || cfg.SandboxTimeLimits.MaxExecTimeoutSeconds != tc.wantExec {
			t.Errorf("unexpected limits for %+v: %v", tc, err)
		}
	}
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
	// Pure Sandbox mode must not require gateway admin credentials.
	t.Setenv("CONTROL_PLANE_GATEWAY_ADMIN_TOKEN", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("valid sandbox config rejected: %v", err)
	}
	seeds, err := SandboxCallerSeeds()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.SandboxEnabled || len(seeds) != 2 {
		t.Fatalf("unexpected sandbox config: %+v", cfg)
	}
	// Empty startup without caller or template env must also succeed.
	t.Setenv("CONTROL_PLANE_SANDBOX_CALLERS_JSON", "")
	if cfg, err := Load(); err != nil || !cfg.SandboxEnabled {
		t.Fatalf("empty sandbox startup rejected: %v", err)
	}
	if emptySeeds, err := SandboxCallerSeeds(); err != nil || len(emptySeeds) != 0 {
		t.Fatalf("unexpected empty caller seeds: %v %v", emptySeeds, err)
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
	})

	t.Run("caller secret reuse, duplicates, ambiguity, and redaction", func(t *testing.T) {
		sharedSecret := randomTestToken(t)

		// Duplicate token across callers
		setValidSandboxEnv(t)
		dupRaw, _ := json.Marshal([]map[string]any{
			{"callerId": "caller-a", "tokens": []string{sharedSecret}, "maxActive": 1, "maxQueued": 1},
			{"callerId": "caller-b", "tokens": []string{sharedSecret}, "maxActive": 1, "maxQueued": 1},
		})
		t.Setenv("CONTROL_PLANE_SANDBOX_CALLERS_JSON", string(dupRaw))
		_, err := SandboxCallerSeeds()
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
		if _, err := SandboxCallerSeeds(); err == nil {
			t.Fatal("duplicate callerId must be rejected")
		}

		// Missing explicit maxActive (ambiguity rejected)
		setValidSandboxEnv(t)
		missingCapRaw, _ := json.Marshal([]map[string]any{
			{"callerId": "caller-a", "tokens": []string{sharedSecret}, "maxQueued": 1},
		})
		t.Setenv("CONTROL_PLANE_SANDBOX_CALLERS_JSON", string(missingCapRaw))
		if _, err := SandboxCallerSeeds(); err == nil {
			t.Fatal("omitted maxActive must be rejected")
		}

		// Unknown field in caller JSON (never echo secret)
		setValidSandboxEnv(t)
		t.Setenv("CONTROL_PLANE_SANDBOX_CALLERS_JSON", `[{"callerId":"caller-a","token":"`+sharedSecret+`","maxActive":1,"maxQueued":1}]`)
		_, err = SandboxCallerSeeds()
		if err == nil || strings.Contains(err.Error(), sharedSecret) {
			t.Fatalf("unknown field in callers JSON must fail without echoing secret: %v", err)
		}
	})
}

func TestLoadSandboxB1GatewayConfigValidation(t *testing.T) {
	t.Run("valid gateway-only config and caller policy", func(t *testing.T) {
		tok1 := setValidSandboxEnv(t)
		tok2 := randomTestToken(t)
		callersRaw, _ := json.Marshal([]map[string]any{
			{
				"callerId":  "caller-gw",
				"tokens":    []string{tok1},
				"maxActive": 2,
				"maxQueued": 4,
				"gateway": map[string]any{
					"models":        []string{"gpt-5.4", "o3-mini"},
					"maxRequests":   100,
					"maxConcurrent": 2,
				},
			},
			{
				"callerId":  "caller-offline",
				"tokens":    []string{tok2},
				"maxActive": 2,
				"maxQueued": 4,
			},
		})
		t.Setenv("CONTROL_PLANE_SANDBOX_CALLERS_JSON", string(callersRaw))
		t.Setenv("CONTROL_PLANE_SANDBOX_GATEWAY_CLUSTER_IP", "10.96.0.82")
		t.Setenv("CONTROL_PLANE_GATEWAY_ADMIN_TOKEN", randomTestToken(t))

		cfg, err := Load()
		if err != nil {
			t.Fatalf("valid B1 sandbox config rejected: %v", err)
		}
		if cfg.SandboxGatewayClusterIP != "10.96.0.82" {
			t.Fatalf("SandboxGatewayClusterIP = %q, want 10.96.0.82", cfg.SandboxGatewayClusterIP)
		}
		seeds, err := SandboxCallerSeeds()
		if err != nil {
			t.Fatal(err)
		}
		if seeds[0].Gateway == nil || len(seeds[0].Gateway.Models) != 2 ||
			seeds[0].Gateway.MaxRequests != 100 || seeds[0].Gateway.MaxConcurrent != 2 {
			t.Fatalf("unexpected caller gateway policy: %+v", seeds[0].Gateway)
		}
		if seeds[1].Gateway != nil {
			t.Fatalf("offline caller must have nil gateway policy: %+v", seeds[1].Gateway)
		}
	})

	t.Run("cluster IP requires gateway admin token and rejects invalid IP literals", func(t *testing.T) {
		setValidSandboxEnv(t)
		t.Setenv("CONTROL_PLANE_SANDBOX_GATEWAY_CLUSTER_IP", "10.96.0.82")
		t.Setenv("CONTROL_PLANE_GATEWAY_ADMIN_TOKEN", "")
		if _, err := Load(); err == nil {
			t.Fatal("missing gateway admin token must fail closed when cluster IP is set")
		}

		for _, badIP := range []string{"gateway-exec", "10.96.0.82/32", "127.0.0.1", "0.0.0.0", "224.0.0.1", " 10.96.0.82"} {
			setValidSandboxEnv(t)
			t.Setenv("CONTROL_PLANE_GATEWAY_ADMIN_TOKEN", randomTestToken(t))
			t.Setenv("CONTROL_PLANE_SANDBOX_GATEWAY_CLUSTER_IP", badIP)
			if _, err := Load(); err == nil {
				t.Fatalf("invalid cluster IP %q must be rejected", badIP)
			}
		}
	})

	t.Run("rejects wildcard, empty, duplicate models, and invalid gateway quotas", func(t *testing.T) {
		badGateways := []map[string]any{
			{"models": []string{}, "maxRequests": 10, "maxConcurrent": 1},
			{"models": []string{"*"}, "maxRequests": 10, "maxConcurrent": 1},
			{"models": []string{"gpt-*"}, "maxRequests": 10, "maxConcurrent": 1},
			{"models": []string{"gpt-5.4", "gpt-5.4"}, "maxRequests": 10, "maxConcurrent": 1},
			{"models": []string{"gpt-5.4"}, "maxRequests": 0, "maxConcurrent": 1},
			{"models": []string{"gpt-5.4"}, "maxRequests": 10001, "maxConcurrent": 1},
			{"models": []string{"gpt-5.4"}, "maxRequests": 10, "maxConcurrent": 0},
			{"models": []string{"gpt-5.4"}, "maxRequests": 10, "maxConcurrent": 33},
			{"models": []string{"gpt-5.4"}, "maxRequests": 10},
		}
		for i, gw := range badGateways {
			tok := setValidSandboxEnv(t)
			raw, _ := json.Marshal([]map[string]any{
				{"callerId": "caller-a", "tokens": []string{tok}, "maxActive": 1, "maxQueued": 1, "gateway": gw},
			})
			t.Setenv("CONTROL_PLANE_SANDBOX_CALLERS_JSON", string(raw))
			if _, err := SandboxCallerSeeds(); err == nil {
				t.Fatalf("case %d invalid caller gateway %v must be rejected", i, gw)
			}
		}
	})
}

func TestLoadSandboxB2InternetConfigValidation(t *testing.T) {
	setValidSandboxEnv(t)
	const callers = "CONTROL_PLANE_SANDBOX_CALLERS_JSON"
	const enabled = "CONTROL_PLANE_SANDBOX_INTERNET_ENABLED"
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	seeds, err := SandboxCallerSeeds()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SandboxInternetEnabled || seeds[0].AllowInternet {
		t.Fatal("unexpected internet access by default")
	}
	t.Setenv(enabled, "true")
	t.Setenv("CONTROL_PLANE_SANDBOX_GATEWAY_CLUSTER_IP", "")
	t.Setenv("CONTROL_PLANE_GATEWAY_ADMIN_TOKEN", "")
	t.Setenv(callers, strings.Replace(os.Getenv(callers), `[{`, `[{"allowInternet":true,`, 1))
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	seeds, err = SandboxCallerSeeds()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.SandboxInternetEnabled || !seeds[0].AllowInternet || seeds[0].Gateway != nil {
		t.Fatal("internet-only caller requires no gateway")
	}
	t.Setenv(enabled, "yes-please")
	if _, err := Load(); err == nil {
		t.Fatal("accepted invalid internet switch")
	}
}
