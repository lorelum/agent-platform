package config

import (
	"bytes"
	"crypto/sha256"

	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"regexp"
	"strings"

	"unicode/utf8"

	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

const (
	// SandboxExecutionNamespace is the fixed Slice A offline execution namespace
	// matching deploy/self-hosted/sandbox/base/namespace.yaml. Keeping it fixed
	// prevents CP restarts from switching namespaces and mistaking live Pods for 404.
	SandboxExecutionNamespace = "ap-sandbox"

	DefaultSandboxServerCASecret  = "sandbox-server-ca"
	DefaultSandboxClientSecret    = "sandbox-cp-client"
	DefaultSandboxGlobalMaxActive = 8
	DefaultSandboxGlobalMaxQueued = 32
)

var sandboxSecretSubdomainRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)*$`)

type rawSandboxCallerGateway struct {
	Models        []string `json:"models"`
	MaxRequests   *int     `json:"maxRequests"`
	MaxConcurrent *int     `json:"maxConcurrent"`
}

type rawSandboxCaller struct {
	CallerID      string                   `json:"callerId"`
	Tokens        []string                 `json:"tokens"`
	MaxActive     *int                     `json:"maxActive"`
	MaxQueued     *int                     `json:"maxQueued"`
	AllowInternet bool                     `json:"allowInternet,omitempty"`
	Gateway       *rawSandboxCallerGateway `json:"gateway,omitempty"`
}

func parseStrictJSONArray[T any](raw string, envName string) ([]T, error) {
	trimmed := bytes.TrimSpace([]byte(raw))
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%s is required when sandbox is enabled", envName)
	}
	if !utf8.Valid(trimmed) {
		return nil, fmt.Errorf("%s must be valid UTF-8", envName)
	}
	if trimmed[0] != '[' {
		return nil, fmt.Errorf("%s must be a JSON array", envName)
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var items []T
	if err := dec.Decode(&items); err != nil {
		// Never echo raw env content (may include secret caller tokens).
		return nil, fmt.Errorf("%s contains invalid JSON or unknown fields", envName)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("%s must contain a single JSON array", envName)
	}

	return items, nil
}

// SandboxCallerSeeds reads the legacy Secret only inside the first enabled bootstrap.
func SandboxCallerSeeds() ([]sandbox.CallerSeed, error) {
	raw := os.Getenv("CONTROL_PLANE_SANDBOX_CALLERS_JSON")
	if raw == "" {
		return nil, nil
	}
	items, err := parseStrictJSONArray[rawSandboxCaller](raw, "CONTROL_PLANE_SANDBOX_CALLERS_JSON")
	if err != nil {
		return nil, err
	}
	out := make([]sandbox.CallerSeed, 0, len(items))
	seenIDs := make(map[string]bool)
	seenTokens := make(map[[32]byte]bool)
	for i, item := range items {
		if item.MaxActive == nil || item.MaxQueued == nil {
			return nil, fmt.Errorf("sandbox caller entry %d requires explicit maxActive and maxQueued", i)
		}
		var gwPolicy *sandbox.CallerGatewayPolicy
		if item.Gateway != nil {
			if item.Gateway.MaxRequests == nil || item.Gateway.MaxConcurrent == nil {
				return nil, fmt.Errorf("sandbox caller entry %d gateway policy requires explicit maxRequests and maxConcurrent", i)
			}
			gwPolicy = &sandbox.CallerGatewayPolicy{
				Models:        append([]string(nil), item.Gateway.Models...),
				MaxRequests:   *item.Gateway.MaxRequests,
				MaxConcurrent: *item.Gateway.MaxConcurrent,
			}
		}
		seed := sandbox.CallerSeed{CallerPolicy: sandbox.CallerPolicy{CallerID: item.CallerID, MaxActive: *item.MaxActive, MaxQueued: *item.MaxQueued, AllowInternet: item.AllowInternet, Gateway: gwPolicy}}
		if seed.Validate() != nil || seenIDs[item.CallerID] || len(item.Tokens) == 0 {
			return nil, fmt.Errorf("invalid or duplicate sandbox caller entry %d", i)
		}
		seenIDs[item.CallerID] = true
		for _, token := range item.Tokens {
			digest := sha256.Sum256([]byte(token))
			if len(token) < 32 || strings.TrimSpace(token) != token || strings.ContainsAny(token, " \t\r\n\x00") || seenTokens[digest] {
				return nil, fmt.Errorf("invalid or duplicate sandbox credential in entry %d", i)
			}
			seenTokens[digest] = true
			seed.Digests = append(seed.Digests, digest)
		}
		out = append(out, seed)
	}
	return out, nil
}

func validateSandboxGatewayClusterIP(raw string) error {
	if strings.TrimSpace(raw) != raw {
		return errors.New("CONTROL_PLANE_SANDBOX_GATEWAY_CLUSTER_IP must not contain whitespace")
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil || addr.Zone() != "" || addr.IsUnspecified() || addr.IsLoopback() || addr.IsMulticast() {
		return fmt.Errorf("CONTROL_PLANE_SANDBOX_GATEWAY_CLUSTER_IP must be a valid ClusterIP literal")
	}
	return nil
}

func (c *Config) validateSandbox() error {
	if !c.SandboxEnabled {
		return nil
	}
	if !c.K8sConfigured {
		return errors.New("sandbox requires Kubernetes configuration (CONTROL_PLANE_K8S_*)")
	}
	if c.SandboxGatewayClusterIP != "" {
		if err := validateSandboxGatewayClusterIP(c.SandboxGatewayClusterIP); err != nil {
			return err
		}
		if c.GatewayAdminToken == "" {
			return errors.New("sandbox gateway capability requires CONTROL_PLANE_GATEWAY_ADMIN_TOKEN")
		}
	}
	if c.K8sNamespace == SandboxExecutionNamespace {
		return errors.New("CP/worker namespace must be isolated from fixed sandbox execution namespace ap-sandbox")
	}
	if c.SandboxServerCASecret == "" || c.SandboxClientSecret == "" || c.SandboxServerCASecret == c.SandboxClientSecret {
		return errors.New("sandbox TLS requires two distinct Secret names")
	}
	if len(c.SandboxServerCASecret) > 253 || !sandboxSecretSubdomainRe.MatchString(c.SandboxServerCASecret) ||
		len(c.SandboxClientSecret) > 253 || !sandboxSecretSubdomainRe.MatchString(c.SandboxClientSecret) {
		return errors.New("sandbox TLS Secret names must be valid DNS-1123 subdomains")
	}
	if c.SandboxGlobalMaxActive < 0 || c.SandboxGlobalMaxQueued < 0 {
		return errors.New("sandbox global max active and queued must be non-negative")
	}
	return nil
}

// Validate checks full control-plane configuration invariants (fail-closed).
func (c *Config) Validate() error {
	return c.validate()
}
