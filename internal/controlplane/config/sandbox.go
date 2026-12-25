package config

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/go-containerregistry/pkg/name"
	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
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
	SandboxDefaultWorkdir         = "/work/workspace"
)

var (
	sandboxSecretSubdomainRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)*$`)
	sandboxDigestRe          = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

// SandboxCaller pairs a domain CallerPolicy with its secret Bearer tokens.
// Tokens live only in config/HTTP auth and are never persisted or logged.
type SandboxCaller struct {
	sandbox.CallerPolicy
	Tokens []string
}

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

type rawSandboxTemplate struct {
	Name              string            `json:"name"`
	Platform          string            `json:"platform,omitempty"`
	ImageDigest       string            `json:"imageDigest"`
	DaemonImageDigest string            `json:"daemonImageDigest"`
	UID               int64             `json:"uid"`
	GID               int64             `json:"gid"`
	DefaultWorkdir    string            `json:"defaultWorkdir,omitempty"`
	DefaultNetwork    string            `json:"defaultNetwork,omitempty"`
	ResourceProfile   string            `json:"resourceProfile,omitempty"`
	DefaultEnv        map[string]string `json:"defaultEnv,omitempty"`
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
	if len(items) == 0 {
		return nil, fmt.Errorf("%s must contain at least one entry", envName)
	}
	return items, nil
}

func parseSandboxCallersJSON(raw string) ([]SandboxCaller, error) {
	items, err := parseStrictJSONArray[rawSandboxCaller](raw, "CONTROL_PLANE_SANDBOX_CALLERS_JSON")
	if err != nil {
		return nil, err
	}
	out := make([]SandboxCaller, 0, len(items))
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
		out = append(out, SandboxCaller{
			CallerPolicy: sandbox.CallerPolicy{
				CallerID:      item.CallerID,
				MaxActive:     *item.MaxActive,
				MaxQueued:     *item.MaxQueued,
				AllowInternet: item.AllowInternet,
				Gateway:       gwPolicy,
			},
			Tokens: append([]string(nil), item.Tokens...),
		})
	}
	return out, nil
}

func parseSandboxTemplatesJSON(raw string) ([]sandbox.TemplateSpec, error) {
	items, err := parseStrictJSONArray[rawSandboxTemplate](raw, "CONTROL_PLANE_SANDBOX_TEMPLATES_JSON")
	if err != nil {
		return nil, err
	}
	out := make([]sandbox.TemplateSpec, 0, len(items))
	for _, item := range items {
		platform := item.Platform
		if platform == "" {
			platform = sandbox.PlatformLinuxAMD64
		}
		workdir := item.DefaultWorkdir
		if workdir == "" {
			workdir = SandboxDefaultWorkdir
		}
		network := item.DefaultNetwork
		if network == "" {
			network = sandbox.NetworkNone
		}
		profile := item.ResourceProfile
		if profile == "" {
			profile = sandbox.ResourceProfileStandard
		}
		var envCopy map[string]string
		if len(item.DefaultEnv) > 0 {
			envCopy = make(map[string]string, len(item.DefaultEnv))
			for k, v := range item.DefaultEnv {
				envCopy[k] = v
			}
		}
		out = append(out, sandbox.TemplateSpec{
			Name:              item.Name,
			Platform:          platform,
			ImageDigest:       item.ImageDigest,
			DaemonImageDigest: item.DaemonImageDigest,
			UID:               item.UID,
			GID:               item.GID,
			DefaultWorkdir:    workdir,
			DefaultNetwork:    network,
			ResourceProfile:   profile,
			DefaultEnv:        envCopy,
		})
	}
	return out, nil
}

func validateStrictPinnedDigest(raw, label string) error {
	ref, err := name.NewDigest(raw, name.StrictValidation)
	if err != nil || ref.Name() != raw || !sandboxDigestRe.MatchString(ref.DigestStr()) {
		return fmt.Errorf("%s must be a canonical repository@sha256:<64-lower-hex> digest reference", label)
	}
	return nil
}

func validateSandboxWorkdir(w string) error {
	if w == SandboxDefaultWorkdir {
		return nil
	}
	if !strings.HasPrefix(w, SandboxDefaultWorkdir+"/") || strings.ContainsRune(w, 0) || strings.HasSuffix(w, "/") {
		return errors.New("sandbox template defaultWorkdir must be /work/workspace or a clean subpath beneath it")
	}
	if path.Clean(w) != w {
		return errors.New("sandbox template defaultWorkdir must be normalized without dot segments")
	}
	return nil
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

func validateSandboxCallerGateway(callerID string, gw *sandbox.CallerGatewayPolicy) error {
	if gw == nil {
		return nil
	}
	if len(gw.Models) == 0 {
		return fmt.Errorf("sandbox caller %q gateway.models must contain at least one exact model name", callerID)
	}
	seenModels := make(map[string]struct{}, len(gw.Models))
	for _, m := range gw.Models {
		if m == "" || len(m) > 256 || !utf8.ValidString(m) || strings.TrimSpace(m) != m || strings.ContainsAny(m, "*? \t\r\n\x00") {
			return fmt.Errorf("sandbox caller %q gateway.models contains invalid or wildcard model name", callerID)
		}
		for _, r := range m {
			if unicode.IsControl(r) || unicode.IsSpace(r) {
				return fmt.Errorf("sandbox caller %q gateway.models contains invalid control or whitespace character", callerID)
			}
		}
		if _, dup := seenModels[m]; dup {
			return fmt.Errorf("sandbox caller %q gateway.models contains duplicate model %q", callerID, m)
		}
		seenModels[m] = struct{}{}
	}
	if gw.MaxRequests < sandbox.GatewayMaxRequestsMin || gw.MaxRequests > sandbox.GatewayMaxRequestsMax {
		return fmt.Errorf("sandbox caller %q gateway.maxRequests must be between %d and %d", callerID, sandbox.GatewayMaxRequestsMin, sandbox.GatewayMaxRequestsMax)
	}
	if gw.MaxConcurrent < sandbox.GatewayMaxConcurrentMin || gw.MaxConcurrent > sandbox.GatewayMaxConcurrentMax {
		return fmt.Errorf("sandbox caller %q gateway.maxConcurrent must be between %d and %d", callerID, sandbox.GatewayMaxConcurrentMin, sandbox.GatewayMaxConcurrentMax)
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
	if c.AdmissionNamespace != "" && c.AdmissionNamespace == SandboxExecutionNamespace {
		return errors.New("admission namespace must be isolated from fixed sandbox execution namespace ap-sandbox")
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
	if len(c.SandboxCallers) == 0 {
		return errors.New("sandbox requires at least one configured caller")
	}
	seenCallers := make(map[string]struct{}, len(c.SandboxCallers))
	seenTokens := make(map[[32]byte]struct{})
	for i, caller := range c.SandboxCallers {
		if !callerIDRe.MatchString(caller.CallerID) {
			return fmt.Errorf("sandbox caller entry %d has invalid callerId", i)
		}
		if _, dup := seenCallers[caller.CallerID]; dup {
			return fmt.Errorf("duplicate sandbox callerId %q", caller.CallerID)
		}
		seenCallers[caller.CallerID] = struct{}{}
		if caller.MaxActive < 0 || caller.MaxQueued < 0 {
			return fmt.Errorf("sandbox caller %q limits must be non-negative", caller.CallerID)
		}
		if err := validateSandboxCallerGateway(caller.CallerID, caller.Gateway); err != nil {
			return err
		}
		if len(caller.Tokens) == 0 {
			return fmt.Errorf("sandbox caller %q must configure at least one token", caller.CallerID)
		}
		for _, tok := range caller.Tokens {
			if len(tok) < 32 || strings.TrimSpace(tok) != tok || strings.ContainsAny(tok, " \t\r\n\x00") {
				return fmt.Errorf("sandbox caller %q has invalid token (must be >= 32 bytes with no whitespace)", caller.CallerID)
			}
			if (c.APIToken != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(c.APIToken)) == 1) ||
				(c.ExecutionToken != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(c.ExecutionToken)) == 1) ||
				(c.GatewayAdminToken != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(c.GatewayAdminToken)) == 1) {
				return fmt.Errorf("sandbox caller %q token must not reuse management, execution, or gateway credentials", caller.CallerID)
			}
			sum := sha256.Sum256([]byte(tok))
			if _, dup := seenTokens[sum]; dup {
				return errors.New("duplicate sandbox caller token detected")
			}
			seenTokens[sum] = struct{}{}
		}
	}

	if len(c.SandboxTemplates) == 0 {
		return errors.New("sandbox requires at least one pinned template")
	}
	seenTemplates := make(map[string]struct{}, len(c.SandboxTemplates))
	for i, tmpl := range c.SandboxTemplates {
		if !callerIDRe.MatchString(tmpl.Name) {
			return fmt.Errorf("sandbox template entry %d has invalid name", i)
		}
		if _, dup := seenTemplates[tmpl.Name]; dup {
			return fmt.Errorf("duplicate sandbox template %q", tmpl.Name)
		}
		seenTemplates[tmpl.Name] = struct{}{}
		if tmpl.Platform != sandbox.PlatformLinuxAMD64 {
			return fmt.Errorf("sandbox template %q platform must be %s", tmpl.Name, sandbox.PlatformLinuxAMD64)
		}
		if err := validateStrictPinnedDigest(tmpl.ImageDigest, fmt.Sprintf("sandbox template %q imageDigest", tmpl.Name)); err != nil {
			return err
		}
		if err := validateStrictPinnedDigest(tmpl.DaemonImageDigest, fmt.Sprintf("sandbox template %q daemonImageDigest", tmpl.Name)); err != nil {
			return err
		}
		if tmpl.UID <= 0 || tmpl.GID <= 0 {
			return fmt.Errorf("sandbox template %q requires positive non-root uid and gid", tmpl.Name)
		}
		if err := validateSandboxWorkdir(tmpl.DefaultWorkdir); err != nil {
			return fmt.Errorf("sandbox template %q: %w", tmpl.Name, err)
		}
		if !daemonv1.IsValidNetwork(tmpl.DefaultNetwork) {
			return fmt.Errorf("sandbox template %q defaultNetwork must be one of %q, %q, %q, %q",
				tmpl.Name, sandbox.NetworkNone, sandbox.NetworkGatewayOnly, sandbox.NetworkInternet, sandbox.NetworkInternetGateway)
		}
		if tmpl.ResourceProfile != sandbox.ResourceProfileStandard {
			return fmt.Errorf("sandbox template %q resourceProfile must be %q in Slice A", tmpl.Name, sandbox.ResourceProfileStandard)
		}
		if err := daemonv1.ValidateExecEnv(tmpl.DefaultEnv); err != nil {
			return fmt.Errorf("sandbox template %q defaultEnv invalid: %w", tmpl.Name, err)
		}
	}
	return nil
}

// Validate checks full control-plane configuration invariants (fail-closed).
func (c *Config) Validate() error {
	return c.validate()
}
