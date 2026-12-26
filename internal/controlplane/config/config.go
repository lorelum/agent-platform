// Package config 加载控制面配置（手写小 config：env/flags/file，不引重型库）。
//
// 配置面（ADR 0001）：监听地址、存储路径、日志级别等。密钥仅走集群 Secret，不入仓库。
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/execution/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

// Config 控制面运行时配置。
type Config struct {
	AdmissionNamespace string
	// ExecutionToken 执行 API 专用 Bearer（ADR 0020 决策 1），与 APIToken 分开，只能调用 /v1/executions*；
	// ExecutionCallerID 是绑定该凭据的固定调用方 ID，幂等作用域用它而不是 token 值。二者全有或全无。
	ExecutionToken        string
	ExecutionCallerID     string
	ExecutionCPImage      string
	EnvironmentRegistries []string
	// ListenAddr HTTP 监听地址（默认 :8080）
	ListenAddr string
	// DBPath SQLite 存储路径（默认 ~/.agent-platform/control-plane.db）
	DBPath string
	// LogLevel 日志级别（debug|info|warn|error，默认 info）
	LogLevel string
	// RuntimeDialTemplate runtime 拨号地址模板（{{service}}/{{namespace}}/{{port}}
	// 占位符；空 = 默认集群内 FQDN——常驻化（#132）即默认形态。host 形态
	// （回滚包）经 env 覆盖（#91 桥接保留）。
	RuntimeDialTemplate string
	// APIToken 是绑定初始化管理员稳定 ID 的独立运维 Bearer，不用于网页登录；
	// env CONTROL_PLANE_TOKEN 由集群 Secret 提供，不随账号密码变更而轮换。
	APIToken string
	// GatewayAdminURL llm-gateway 管理面地址（默认 gateway-admin-v2:8081）。
	GatewayAdminURL string
	// GatewayAdminToken llm-gateway 管理面 Bearer token；只来自 Secret/env，不入库。
	GatewayAdminToken string
	// Kubernetes REST 访问配置，三形态（#132 判定规则）：
	// ① 显式 env（host 形态）：API URL + CA + token/token 文件，全有或全无；
	// ② in-cluster ServiceAccount 投影：无显式 env 时自动发现（tcp 部署态）；
	// ③ 全缺：本地 HTTP/DB 开发，无 worker 运维通道。
	K8sAPIURL     string
	K8sToken      string
	K8sTokenFile  string
	K8sCAFile     string
	K8sNamespace  string
	K8sConfigured bool
	MaxContainers int
	// Paseo is exposed by Central. CP validates access on the private listener
	// and derives the same hostname used in the console.
	PaseoExposureEnabled bool
	PaseoDomainSuffix    string // hostname = ctr-<hex12>.<suffix>，多标签域，如 agent.example.internal

	// Sandbox (Slice A/B1/B2 ephemeral Sandbox lifecycle) is independently disabled by default,
	// uses the fixed execution namespace ap-sandbox, and does not depend on
	// ExecutionToken or legacy Pi admission. Setting SandboxGatewayClusterIP enables
	// gateway model access backed by the existing llm-gateway admin client; setting
	// SandboxInternetEnabled enables controlled public internet egress modes (Pod-labeled
	// for deployer-managed egress/DNS policies).
	SandboxEnabled          bool
	SandboxInternetEnabled  bool
	SandboxServerCASecret   string
	SandboxClientSecret     string
	SandboxGatewayClusterIP string
	SandboxGlobalMaxActive  int
	SandboxGlobalMaxQueued  int
	SandboxTimeLimits       sandbox.TimeLimits
	SandboxCallers          []SandboxCaller
	SandboxTemplates        []sandbox.TemplateSpec
}

// Load 从 env + flags 加载配置（env 优先，未设用默认值）。
// env 驱动为常态形态（ADR 0008 常驻化后 env 全量即真源）；file 加载按需再加。
func Load() (*Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve home dir: %w", err)
	}
	maxContainers, err := intEnvOr("CONTROL_PLANE_MAX_CONTAINERS", 10)
	if err != nil {
		return nil, err
	}
	paseoExposure, err := boolEnvOr("CONTROL_PLANE_PASEO_EXPOSURE_ENABLED", false)
	if err != nil {
		return nil, err
	}
	sandboxEnabled, err := boolEnvOr("CONTROL_PLANE_SANDBOX_ENABLED", false)
	if err != nil {
		return nil, err
	}
	sandboxInternetEnabled, err := boolEnvOr("CONTROL_PLANE_SANDBOX_INTERNET_ENABLED", false)
	if err != nil {
		return nil, err
	}
	sandboxGlobalMaxActive, err := intEnvOr("CONTROL_PLANE_SANDBOX_GLOBAL_MAX_ACTIVE", DefaultSandboxGlobalMaxActive)
	if err != nil {
		return nil, err
	}
	sandboxGlobalMaxQueued, err := intEnvOr("CONTROL_PLANE_SANDBOX_GLOBAL_MAX_QUEUED", DefaultSandboxGlobalMaxQueued)
	if err != nil {
		return nil, err
	}
	var limits sandbox.TimeLimits
	limits.MaxTTLSeconds, err = intEnvOr("CONTROL_PLANE_SANDBOX_MAX_TTL_SECONDS", sandbox.DefaultMaxTTLSeconds)
	if err != nil {
		return nil, err
	}
	limits.MaxExecTimeoutSeconds, err = intEnvOr("CONTROL_PLANE_SANDBOX_MAX_EXEC_TIMEOUT_SECONDS", daemonv1.LegacyExecMaxTimeoutSeconds)
	if err != nil {
		return nil, err
	}
	if err := limits.Validate(); err != nil {
		return nil, err
	}
	var sandboxCallers []SandboxCaller
	var sandboxTemplates []sandbox.TemplateSpec
	if sandboxEnabled {
		sandboxCallers, err = parseSandboxCallersJSON(os.Getenv("CONTROL_PLANE_SANDBOX_CALLERS_JSON"))
		if err != nil {
			return nil, err
		}
		sandboxTemplates, err = parseSandboxTemplatesJSON(os.Getenv("CONTROL_PLANE_SANDBOX_TEMPLATES_JSON"))
		if err != nil {
			return nil, err
		}
	}
	c := &Config{
		AdmissionNamespace:      os.Getenv("CONTROL_PLANE_ADMISSION_NAMESPACE"),
		ExecutionToken:          os.Getenv("CONTROL_PLANE_EXECUTION_TOKEN"),
		ExecutionCallerID:       os.Getenv("CONTROL_PLANE_EXECUTION_CALLER_ID"),
		ExecutionCPImage:        os.Getenv("CONTROL_PLANE_EXECUTION_CP_IMAGE"),
		EnvironmentRegistries:   splitEnvironmentRegistries(os.Getenv("CONTROL_PLANE_ENVIRONMENT_REGISTRIES")),
		ListenAddr:              envOr("CONTROL_PLANE_LISTEN", ":8080"),
		DBPath:                  envOr("CONTROL_PLANE_DB", home+"/.agent-platform/control-plane.db"),
		LogLevel:                envOr("CONTROL_PLANE_LOG_LEVEL", "info"),
		APIToken:                os.Getenv("CONTROL_PLANE_TOKEN"),
		GatewayAdminURL:         envOr("CONTROL_PLANE_GATEWAY_ADMIN_URL", "http://gateway-admin-v2:8081"),
		GatewayAdminToken:       os.Getenv("CONTROL_PLANE_GATEWAY_ADMIN_TOKEN"),
		K8sAPIURL:               os.Getenv("CONTROL_PLANE_K8S_API_URL"),
		K8sToken:                os.Getenv("CONTROL_PLANE_K8S_TOKEN"),
		K8sTokenFile:            os.Getenv("CONTROL_PLANE_K8S_TOKEN_FILE"),
		K8sCAFile:               os.Getenv("CONTROL_PLANE_K8S_CA_FILE"),
		K8sNamespace:            envOr("CONTROL_PLANE_K8S_NAMESPACE", "agents"),
		RuntimeDialTemplate:     os.Getenv("CONTROL_PLANE_RUNTIME_DIAL_TEMPLATE"),
		MaxContainers:           maxContainers,
		PaseoExposureEnabled:    paseoExposure,
		PaseoDomainSuffix:       os.Getenv("CONTROL_PLANE_PASEO_DOMAIN_SUFFIX"),
		SandboxEnabled:          sandboxEnabled,
		SandboxInternetEnabled:  sandboxInternetEnabled,
		SandboxServerCASecret:   envOr("CONTROL_PLANE_SANDBOX_SERVER_CA_SECRET", DefaultSandboxServerCASecret),
		SandboxClientSecret:     envOr("CONTROL_PLANE_SANDBOX_CLIENT_SECRET", DefaultSandboxClientSecret),
		SandboxGatewayClusterIP: os.Getenv("CONTROL_PLANE_SANDBOX_GATEWAY_CLUSTER_IP"),
		SandboxGlobalMaxActive:  sandboxGlobalMaxActive,
		SandboxGlobalMaxQueued:  sandboxGlobalMaxQueued,
		SandboxTimeLimits:       limits,
		SandboxCallers:          sandboxCallers,
		SandboxTemplates:        sandboxTemplates,
	}
	applyInClusterDefaults(c)
	if err := c.validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// inClusterSADir in-cluster ServiceAccount 投影目录（包级变量，同包测试可覆写）。
var inClusterSADir = "/var/run/secrets/kubernetes.io/serviceaccount"

// applyInClusterDefaults 无显式 K8s env 时尝试 in-cluster 配置（#132 判定规则）：
// apiserver 地址取自集群环境（KUBERNETES_SERVICE_HOST/PORT），CA 与 token 走
// kubelet 投影文件（token ~1h 轮换，消费侧按文件读取自动跟随）。投影缺失或不在
// 集群内 = 未配置（仍可运行本地 HTTP/DB；显式配置残缺由 validate 拒绝）。
func applyInClusterDefaults(c *Config) {
	if c.K8sAPIURL != "" || c.K8sCAFile != "" || c.K8sToken != "" || c.K8sTokenFile != "" {
		return // 显式 env 存在（哪怕部分）——in-cluster 不参与，残缺交 validate 拒
	}
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return
	}
	tokenFile := filepath.Join(inClusterSADir, "token")
	caFile := filepath.Join(inClusterSADir, "ca.crt")
	for _, p := range []string{tokenFile, caFile} {
		if st, err := os.Stat(p); err != nil || st.IsDir() {
			return
		}
	}
	c.K8sAPIURL = "https://" + net.JoinHostPort(host, port)
	c.K8sCAFile = caFile
	c.K8sTokenFile = tokenFile
}

// domainSuffixRe 多标签域名（如 example.internal）：小写字母数字/连字符标签，
// 至少两级——paseo 暴露面的 hostname 后缀形态。
var domainSuffixRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

var callerIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// validate 校验配置合法性（fail-closed：非法值启动即报错，不静默）。
func (c *Config) validate() error {
	if c.MaxContainers < 1 {
		return fmt.Errorf("max containers 必须大于 0")
	}
	if c.ListenAddr == "" {
		return fmt.Errorf("listen addr 不能为空")
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("非法 log level %q（debug|info|warn|error）", c.LogLevel)
	}
	// 认证形态（#91/#132）：Bearer token（env）或 token 文件（in-cluster 投影），
	// 二者互斥；全量 = API URL + CA + 恰好一个认证来源，部分设置 fail-closed。
	if c.K8sToken != "" && c.K8sTokenFile != "" {
		return fmt.Errorf("Kubernetes 认证互斥：CONTROL_PLANE_K8S_TOKEN 与 CONTROL_PLANE_K8S_TOKEN_FILE（或 in-cluster 投影）不得同时生效")
	}
	authSet := c.K8sToken != "" || c.K8sTokenFile != ""
	k8sAny := c.K8sAPIURL != "" || c.K8sCAFile != "" || authSet
	c.K8sConfigured = c.K8sAPIURL != "" && c.K8sCAFile != "" && authSet
	if k8sAny && !c.K8sConfigured {
		return fmt.Errorf("Kubernetes 配置不完整：须同时设置 API URL、CA 文件与 Bearer token（或 token 文件）")
	}
	if c.K8sNamespace == "" {
		return fmt.Errorf("Kubernetes namespace 不能为空")
	}
	if c.K8sConfigured {
		u, err := url.Parse(c.K8sAPIURL)
		if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("非法 Kubernetes API URL %q", c.K8sAPIURL)
		}
		if _, err := os.ReadFile(c.K8sCAFile); err != nil {
			return fmt.Errorf("读取 Kubernetes CA 文件 %q: %w", c.K8sCAFile, err)
		}
	}
	// 拨号模板（#91）：非空时须可构成带端口的地址（含 ":" 或 {{port}} 占位符）。
	if c.RuntimeDialTemplate != "" && !strings.Contains(c.RuntimeDialTemplate, ":") && !strings.Contains(c.RuntimeDialTemplate, "{{port}}") {
		return fmt.Errorf("非法 runtime 拨号模板 %q（须含端口或 {{port}} 占位符）", c.RuntimeDialTemplate)
	}
	if (c.ExecutionToken == "") != (c.ExecutionCallerID == "") {
		return fmt.Errorf("execution token 与 caller id 必须同时设置")
	}
	if c.ExecutionToken != "" {
		ref, imageErr := name.NewDigest(c.ExecutionCPImage, name.StrictValidation)
		if imageErr != nil || ref.Name() != c.ExecutionCPImage || !regexp.MustCompile(`^sha256:[a-f0-9]{64}$`).MatchString(ref.DigestStr()) {
			return fmt.Errorf("execution CP image must be an immutable repository@sha256:digest reference")
		}
		if !c.K8sConfigured || c.AdmissionNamespace == "" || c.GatewayAdminToken == "" {
			return fmt.Errorf("execution requires Kubernetes, environment admission and gateway admin credentials")
		}
		if len(c.ExecutionToken) < 32 || c.ExecutionToken == c.APIToken {
			return fmt.Errorf("execution token 至少 32 字节且必须不同于 CONTROL_PLANE_TOKEN")
		}
		if !callerIDRe.MatchString(c.ExecutionCallerID) {
			return fmt.Errorf("非法 execution caller id %q", c.ExecutionCallerID)
		}
	}
	if c.AdmissionNamespace != "" || len(c.EnvironmentRegistries) > 0 {
		if c.AdmissionNamespace == "" || len(c.EnvironmentRegistries) == 0 || !c.K8sConfigured {
			return fmt.Errorf("environment admission requires namespace, registry prefixes and Kubernetes configuration")
		}
		if !regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`).MatchString(c.AdmissionNamespace) {
			return fmt.Errorf("invalid admission namespace")
		}
		if c.AdmissionNamespace == c.K8sNamespace {
			return fmt.Errorf("admission namespace must be separate from worker namespace")
		}
		if err := environment.ValidatePrefixes(c.EnvironmentRegistries); err != nil {
			return err
		}
	}
	// Central admission requires Kubernetes lifecycle evidence and the existing domain suffix.
	if c.PaseoExposureEnabled {
		if !c.K8sConfigured {
			return fmt.Errorf("paseo admission requires Kubernetes configuration (CONTROL_PLANE_K8S_*)")
		}
		if !domainSuffixRe.MatchString(c.PaseoDomainSuffix) {
			return fmt.Errorf("非法 paseo 域后缀 %q（如 example.internal；小写字母数字与连字符的多标签域名）", c.PaseoDomainSuffix)
		}
	}

	if err := c.validateSandbox(); err != nil {
		return err
	}

	u, err := url.Parse(c.GatewayAdminURL)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("非法 gateway admin URL %q", c.GatewayAdminURL)
	}
	return nil
}

func intEnvOr(key string, def int) (int, error) {
	if raw := os.Getenv(key); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil {
			return 0, fmt.Errorf("非法 %s %q: %w", key, raw, err)
		}
		return value, nil
	}
	return def, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// boolEnvOr 布尔 env（strconv.ParseBool 语义：1/t/T/true/TRUE 等）；
// 非法值显式报错（fail-closed，不静默取默认）。
func boolEnvOr(key string, def bool) (bool, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return def, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("非法 %s %q: %w", key, raw, err)
	}
	return v, nil
}

func splitEnvironmentRegistries(raw string) []string {
	if raw == "" {
		return nil
	}
	result := strings.Split(raw, ",")
	for i := range result {
		result[i] = strings.TrimSpace(result[i])
	}
	return result
}
