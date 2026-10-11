// Package config 加载控制面配置（手写小 config：env/flags/file，不引重型库）。
//
// 配置面（ADR 0001）：监听地址、存储路径、日志级别等。密钥不在此（走集群
// Secret，AP-11 红线——仓库零明文）。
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
	"github.com/lorelum/agent-platform/internal/execution/environment"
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
	// RuntimeTransport TS 运维 runtime传输形态（ADR 0005）：stdio=开发态本地 spawn；
	// tcp=部署态拨号 worker :4600。与 Kubernetes 配置构成双向禁则（见 validate）。
	RuntimeTransport string
	// RuntimeDialTemplate runtime 拨号地址模板（{{service}}/{{namespace}}/{{port}}
	// 占位符；空 = 默认集群内 FQDN——常驻化（#132）即默认形态。host 形态
	// （回滚包）经 env 覆盖（#91 桥接保留）。
	RuntimeDialTemplate string
	// APIToken 控制面 API 访问 token（Bearer 认证；env CONTROL_PLANE_TOKEN 注入，
	// 集群 Secret 提供——密钥不入仓库，AP-11 红线）
	APIToken string
	// NodePath node 可执行路径（跑 agent-runtime TS 运维 runtime，默认 "node"）
	NodePath string
	// AgentRuntimeEntry agent-runtime 入口 JS（默认 agents/codex/ops-runtime/dist/index.js）
	AgentRuntimeEntry string
	// AgentRuntimeCwd agent-runtime 工作目录
	AgentRuntimeCwd string
	// GatewayAdminURL llm-gateway 管理面地址（默认 gateway-admin-v2:8081）。
	GatewayAdminURL string
	// GatewayDataURL llm-gateway 数据面地址（默认 gateway:8080）。
	GatewayDataURL string
	// GatewayAdminToken llm-gateway 管理面 Bearer token；只来自 Secret/env，不入库。
	GatewayAdminToken string
	// Kubernetes REST 访问配置，三形态（#132 判定规则）：
	// ① 显式 env（host 形态）：API URL + CA + token/token 文件，全有或全无；
	// ② in-cluster ServiceAccount 投影：无显式 env 时自动发现（tcp 部署态）；
	// ③ 全缺：stdio 本地开发形态（tcp 由 validate 双向禁则拒启）。
	K8sAPIURL     string
	K8sToken      string
	K8sTokenFile  string
	K8sCAFile     string
	K8sNamespace  string
	K8sConfigured bool
	// Worker 镜像期望态由 DB framework_images 管理（#206，ADR 0016）。
	WorkerSecretName string
	MaxContainers    int
	// Paseo 暴露面（#127 中心分发 + CP vhost；入口见 ADR 0015 内网化）：启用后
	// CP 监听 vhost 端口按 Host 分发到 worker Service :6767，worker 的 paseo
	// config hostnames 派生 ctr-<hex12>.<域>。未启用 = 不监听、不派生
	//（零行为变化）。
	PaseoExposureEnabled bool
	PaseoDomainSuffix    string // hostname = ctr-<hex12>.<suffix>，多标签域，如 agent.internal.lorelum.com
	// PaseoVhostListen vhost 监听地址：必须为具体 IP 字面量:port（常驻化后
	// 经 downward API 注入 Pod IP；禁通配地址——vhost 仅集群内可达，入口为
	// 集群私有内网 Traefik，ADR 0015）。
	PaseoVhostListen string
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
	c := &Config{
		AdmissionNamespace:    os.Getenv("CONTROL_PLANE_ADMISSION_NAMESPACE"),
		ExecutionToken:        os.Getenv("CONTROL_PLANE_EXECUTION_TOKEN"),
		ExecutionCallerID:     os.Getenv("CONTROL_PLANE_EXECUTION_CALLER_ID"),
		ExecutionCPImage:      os.Getenv("CONTROL_PLANE_EXECUTION_CP_IMAGE"),
		EnvironmentRegistries: splitEnvironmentRegistries(os.Getenv("CONTROL_PLANE_ENVIRONMENT_REGISTRIES")),
		ListenAddr:            envOr("CONTROL_PLANE_LISTEN", ":8080"),
		DBPath:                envOr("CONTROL_PLANE_DB", home+"/.agent-platform/control-plane.db"),
		LogLevel:              envOr("CONTROL_PLANE_LOG_LEVEL", "info"),
		// TS 运维 runtime传输形态（ADR 0005）：stdio=开发态本地 spawn（默认）；
		// tcp=部署态拨号 worker :4600。与 Kubernetes 配置双向互斥（见 validate）。
		RuntimeTransport: envOr("CONTROL_PLANE_RUNTIME_TRANSPORT", "stdio"),
		APIToken:         os.Getenv("CONTROL_PLANE_TOKEN"),
		// agent-runtime 路径：默认仓库内相对（dev 从仓库根跑）；部署时 env 覆盖
		NodePath:             envOr("CONTROL_PLANE_NODE", "node"),
		AgentRuntimeEntry:    envOr("CONTROL_PLANE_AGENT_RUNTIME", "agents/codex/ops-runtime/dist/index.js"),
		AgentRuntimeCwd:      cwdOr(""),
		GatewayAdminURL:      envOr("CONTROL_PLANE_GATEWAY_ADMIN_URL", "http://gateway-admin-v2:8081"),
		GatewayDataURL:       envOr("CONTROL_PLANE_GATEWAY_DATA_URL", "http://gateway:8080"),
		GatewayAdminToken:    os.Getenv("CONTROL_PLANE_GATEWAY_ADMIN_TOKEN"),
		K8sAPIURL:            os.Getenv("CONTROL_PLANE_K8S_API_URL"),
		K8sToken:             os.Getenv("CONTROL_PLANE_K8S_TOKEN"),
		K8sTokenFile:         os.Getenv("CONTROL_PLANE_K8S_TOKEN_FILE"),
		K8sCAFile:            os.Getenv("CONTROL_PLANE_K8S_CA_FILE"),
		K8sNamespace:         envOr("CONTROL_PLANE_K8S_NAMESPACE", "agents"),
		RuntimeDialTemplate:  os.Getenv("CONTROL_PLANE_RUNTIME_DIAL_TEMPLATE"),
		WorkerSecretName:     envOr("CONTROL_PLANE_WORKER_SECRET_NAME", "happy-secrets"),
		MaxContainers:        maxContainers,
		PaseoExposureEnabled: paseoExposure,
		PaseoDomainSuffix:    os.Getenv("CONTROL_PLANE_PASEO_DOMAIN_SUFFIX"),
		PaseoVhostListen:     os.Getenv("CONTROL_PLANE_PASEO_VHOST_LISTEN"),
	}
	// in-cluster 发现仅 tcp 部署形态启用（#132 判定规则：stdio + 无显式 env =
	// 本地开发——即便进程恰在带 ServiceAccount 的 Pod 内也不自动纳管，否则
	// stdio+K8sConfigured 触发双向禁则误拒本地开发形态）
	if c.RuntimeTransport == "tcp" {
		applyInClusterDefaults(c)
	}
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
// 集群内 = 未配置（stdio 本地开发继续可用；tcp 由 validate 双向禁则拒启）。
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

// domainSuffixRe 多标签域名（如 lorelum.com）：小写字母数字/连字符标签，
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
	switch c.RuntimeTransport {
	case "stdio", "tcp":
	default:
		return fmt.Errorf("非法 runtime transport %q（stdio|tcp）", c.RuntimeTransport)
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
	// 传输形态与 Kubernetes 配置的双向禁则（fail-closed，#87）：tcp 需要
	// 集群对象与 Service :4600 作为连接目标；stdio+k8s 则是「本地 spawn 的
	// runtime 服务远端 worker」的无效组合（provision 必停 runtime_unavailable）。
	if c.RuntimeTransport == "tcp" && !c.K8sConfigured {
		return fmt.Errorf("runtime transport=tcp 需要配置 Kubernetes（CONTROL_PLANE_K8S_*）")
	}
	if c.RuntimeTransport == "stdio" && c.K8sConfigured {
		return fmt.Errorf("已配置 Kubernetes 时 runtime transport 必须为 tcp（stdio 本地 runtime 无法服务远端 worker）")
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
	// Paseo 暴露面（#127）：启用即要求齐全且收口（fail-closed，不静默降级）。
	if c.PaseoExposureEnabled {
		if !c.K8sConfigured {
			return fmt.Errorf("paseo 暴露面需要 Kubernetes 配置（worker Service 路由，CONTROL_PLANE_K8S_*）")
		}
		if !domainSuffixRe.MatchString(c.PaseoDomainSuffix) {
			return fmt.Errorf("非法 paseo 域后缀 %q（如 lorelum.com；小写字母数字与连字符的多标签域名）", c.PaseoDomainSuffix)
		}
		host, port, err := net.SplitHostPort(c.PaseoVhostListen)
		if err != nil || port == "" {
			return fmt.Errorf("非法 paseo vhost 监听地址 %q（须为 IP:port）", c.PaseoVhostListen)
		}
		// 通配地址 = 全部接口可达，破坏「vhost 仅集群内可达（私有 Traefik
		// 入口，ADR 0015），无公网入口」的边界——启动即拒。
		if host == "" || host == "0.0.0.0" || host == "::" || strings.EqualFold(host, "[::]") {
			return fmt.Errorf("paseo vhost 监听地址 %q 必须绑定具体 IP（禁通配地址——vhost 仅集群内可达，入口为集群私有内网 Traefik（ADR 0015），无公网入口）", c.PaseoVhostListen)
		}
		// 必须 IP 字面量（review S2）：localhost/主机名能 bind 成功，但
		// Traefik 经 worker-router Service 转发到的是具体 pod IP——非字面量
		// = 流量永远到不了 CP 且无日志指向配置（错误离症状远），fail-closed 拒绝。
		if net.ParseIP(host) == nil {
			return fmt.Errorf("paseo vhost 监听地址 %q 必须为 IP 字面量（与 worker-router Service 接线对齐；主机名/localhost 不接受）", c.PaseoVhostListen)
		}
	}

	for name, raw := range map[string]string{
		"gateway admin URL": c.GatewayAdminURL,
		"gateway data URL":  c.GatewayDataURL,
	} {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("非法 %s %q", name, raw)
		}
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

// cwdOr 返回当前工作目录（def 为空时），供相对路径默认值。
func cwdOr(def string) string {
	if def != "" {
		return def
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return cwd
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
