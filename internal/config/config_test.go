package config

import (
	"os"
	"strings"
	"testing"
)

// 用 t.Setenv 隔离 env（自动恢复），测 env 覆盖与默认值。
func TestLoadDefaults(t *testing.T) {
	// 清掉相关 env 测默认
	for _, k := range []string{"CONTROL_PLANE_LISTEN", "CONTROL_PLANE_DB", "CONTROL_PLANE_LOG_LEVEL", "CONTROL_PLANE_GATEWAY_ADMIN_URL", "CONTROL_PLANE_GATEWAY_DATA_URL", "CONTROL_PLANE_GATEWAY_ADMIN_TOKEN", "CONTROL_PLANE_K8S_API_URL", "CONTROL_PLANE_K8S_TOKEN", "CONTROL_PLANE_K8S_CA_FILE", "CONTROL_PLANE_K8S_NAMESPACE", "CONTROL_PLANE_WORKER_IMAGE_DIGEST"} {
		t.Setenv(k, "")
	}
	c, err := Load()
	if err != nil {
		t.Fatalf("Load() 默认值失败: %v", err)
	}
	if c.ListenAddr != ":8080" {
		t.Errorf("默认 ListenAddr = %q, want :8080", c.ListenAddr)
	}
	if !strings.Contains(c.DBPath, ".agent-platform/control-plane.db") {
		t.Errorf("默认 DBPath = %q, want 含 ~/.agent-platform/control-plane.db", c.DBPath)
	}
	if c.LogLevel != "info" {
		t.Errorf("默认 LogLevel = %q, want info", c.LogLevel)
	}
	if c.RuntimeTransport != "stdio" {
		t.Errorf("默认 RuntimeTransport = %q, want stdio", c.RuntimeTransport)
	}
	if c.GatewayAdminURL != "http://gateway-admin-v2:8081" || c.GatewayDataURL != "http://gateway:8080" {
		t.Errorf("gateway defaults = %q/%q", c.GatewayAdminURL, c.GatewayDataURL)
	}
}

func TestLoadEnvOverride(t *testing.T) {
	t.Setenv("CONTROL_PLANE_LISTEN", "127.0.0.1:9999")
	t.Setenv("CONTROL_PLANE_LOG_LEVEL", "debug")
	c, err := Load()
	if err != nil {
		t.Fatalf("Load() env 覆盖失败: %v", err)
	}
	if c.ListenAddr != "127.0.0.1:9999" {
		t.Errorf("ListenAddr = %q, want 127.0.0.1:9999", c.ListenAddr)
	}
	if c.LogLevel != "debug" {
		t.Errorf("LogLevel = %q, want debug", c.LogLevel)
	}
}

func TestLoadInvalidLogLevel(t *testing.T) {
	t.Setenv("CONTROL_PLANE_LOG_LEVEL", "verbose") // 非法值
	if _, err := Load(); err == nil {
		t.Fatal("非法 log level 应报错（fail-closed），却通过了")
	}
}

func TestLoadRejectsInvalidGatewayURL(t *testing.T) {
	t.Setenv("CONTROL_PLANE_GATEWAY_ADMIN_URL", "http://gateway-admin-v2:8081/admin")
	if _, err := Load(); err == nil {
		t.Fatal("invalid gateway URL should fail")
	}
}

// setKubernetesEnv 完整的 Kubernetes 配置（供传输形态禁则测试复用）。
func setKubernetesEnv(t *testing.T) {
	t.Helper()
	t.Setenv("CONTROL_PLANE_K8S_API_URL", "http://127.0.0.1:6443")
	t.Setenv("CONTROL_PLANE_K8S_TOKEN", "test-token")
	ca := t.TempDir() + "/ca.pem"
	if err := os.WriteFile(ca, []byte("not-a-certificate"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONTROL_PLANE_K8S_CA_FILE", ca)
	t.Setenv("CONTROL_PLANE_WORKER_IMAGE_DIGEST", "sha256:"+strings.Repeat("a", 64))
}

func TestLoadKubernetesConfig(t *testing.T) {
	setKubernetesEnv(t)
	t.Setenv("CONTROL_PLANE_RUNTIME_TRANSPORT", "tcp")
	if _, err := Load(); err != nil {
		// Config validation only checks that the CA file is readable. Certificate
		// parsing belongs to the REST reader constructor.
		t.Fatalf("readable Kubernetes config should load: %v", err)
	}
}

func TestLoadRejectsPartialKubernetesConfig(t *testing.T) {
	t.Setenv("CONTROL_PLANE_K8S_API_URL", "http://127.0.0.1:6443")
	t.Setenv("CONTROL_PLANE_K8S_TOKEN", "")
	t.Setenv("CONTROL_PLANE_K8S_CA_FILE", "")
	t.Setenv("CONTROL_PLANE_WORKER_IMAGE_DIGEST", "")
	if _, err := Load(); err == nil {
		t.Fatal("partial Kubernetes config should fail")
	}
}

func TestLoadRejectsKubernetesURLPath(t *testing.T) {
	t.Setenv("CONTROL_PLANE_K8S_API_URL", "http://127.0.0.1:6443/api")
	t.Setenv("CONTROL_PLANE_K8S_TOKEN", "test-token")
	t.Setenv("CONTROL_PLANE_K8S_CA_FILE", t.TempDir()+"/ca.pem")
	if err := os.WriteFile(os.Getenv("CONTROL_PLANE_K8S_CA_FILE"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(); err == nil {
		t.Fatal("Kubernetes API URL with path should fail")
	}
}

func TestLoadRejectsInvalidWorkerImageDigest(t *testing.T) {
	ca := t.TempDir() + "/ca.pem"
	if err := os.WriteFile(ca, []byte("not-a-certificate"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONTROL_PLANE_K8S_API_URL", "http://127.0.0.1:6443")
	t.Setenv("CONTROL_PLANE_K8S_TOKEN", "test-token")
	t.Setenv("CONTROL_PLANE_K8S_CA_FILE", ca)
	for _, digest := range []string{"sha256:abc", "sha256:" + strings.Repeat("G", 64), "sha256:" + strings.Repeat("a", 63)} {
		t.Run(digest, func(t *testing.T) {
			t.Setenv("CONTROL_PLANE_WORKER_IMAGE_DIGEST", digest)
			if _, err := Load(); err == nil {
				t.Fatalf("digest %q should be rejected", digest)
			}
		})
	}
}

// TestLoadTransportRules 传输形态双向禁则（fail-closed，#87）。
func TestLoadTransportRules(t *testing.T) {
	t.Setenv("CONTROL_PLANE_RUNTIME_TRANSPORT", "grpc")
	if _, err := Load(); err == nil {
		t.Fatal("非法 transport 值应报错")
	}

	t.Setenv("CONTROL_PLANE_RUNTIME_TRANSPORT", "tcp")
	if _, err := Load(); err == nil {
		t.Fatal("tcp 无 Kubernetes 配置应报错")
	}

	setKubernetesEnv(t)
	t.Setenv("CONTROL_PLANE_RUNTIME_TRANSPORT", "stdio")
	if _, err := Load(); err == nil {
		t.Fatal("stdio + Kubernetes 配置应报错（无效组合）")
	}

	t.Setenv("CONTROL_PLANE_RUNTIME_TRANSPORT", "tcp")
	if _, err := Load(); err != nil {
		t.Fatalf("tcp + Kubernetes 配置应通过: %v", err)
	}
}

// —— Kubernetes 认证（Bearer token）与拨号模板 ——

// setK8sEnv Bearer token 认证三件套（#109 X509 临时桥接移除后唯一形态）。
func setK8sEnv(t *testing.T) {
	t.Helper()
	t.Setenv("CONTROL_PLANE_K8S_API_URL", "https://127.0.0.1:6443")
	t.Setenv("CONTROL_PLANE_K8S_TOKEN", "test-sa-token")
	dir := t.TempDir()
	ca := dir + "/ca.pem"
	if err := os.WriteFile(ca, []byte("ca"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONTROL_PLANE_K8S_CA_FILE", ca)
	t.Setenv("CONTROL_PLANE_WORKER_IMAGE_DIGEST", "sha256:"+strings.Repeat("a", 64))
}

func TestLoadK8sIncompleteFails(t *testing.T) {
	setK8sEnv(t)
	t.Setenv("CONTROL_PLANE_RUNTIME_TRANSPORT", "tcp")
	t.Setenv("CONTROL_PLANE_K8S_CA_FILE", "") // URL+认证在、CA 缺
	if _, err := Load(); err == nil {
		t.Fatal("配置不完整（缺 CA）应 fail-closed")
	}
}

func TestLoadRuntimeDialTemplate(t *testing.T) {
	setK8sEnv(t)
	t.Setenv("CONTROL_PLANE_RUNTIME_TRANSPORT", "tcp")
	t.Setenv("CONTROL_PLANE_RUNTIME_DIAL_TEMPLATE", "{{service}}.{{namespace}}.svc.cluster.local:{{port}}")
	if cfg, err := Load(); err != nil || cfg.RuntimeDialTemplate == "" {
		t.Fatalf("合法模板应加载: cfg=%+v err=%v", cfg, err)
	}
	t.Setenv("CONTROL_PLANE_RUNTIME_DIAL_TEMPLATE", "10.0.0.1:4600") // 字面地址合法
	if _, err := Load(); err != nil {
		t.Fatalf("字面地址模板应合法: %v", err)
	}
	t.Setenv("CONTROL_PLANE_RUNTIME_DIAL_TEMPLATE", "no-port-here") // 无端口无占位符
	if _, err := Load(); err == nil {
		t.Fatal("无端口模板应 fail-closed")
	}
}

// setPaseoExposureEnv 启用 paseo 暴露面的合法完整配置（复用 k8s 完整面）。
func setPaseoExposureEnv(t *testing.T) {
	t.Helper()
	setKubernetesEnv(t)
	t.Setenv("CONTROL_PLANE_RUNTIME_TRANSPORT", "tcp")
	t.Setenv("CONTROL_PLANE_PASEO_EXPOSURE_ENABLED", "true")
	t.Setenv("CONTROL_PLANE_PASEO_DOMAIN_SUFFIX", "lorelum.com")
	t.Setenv("CONTROL_PLANE_PASEO_VHOST_LISTEN", "10.42.0.1:8091")
}

func TestLoadPaseoExposureValid(t *testing.T) {
	setPaseoExposureEnv(t)
	c, err := Load()
	if err != nil {
		t.Fatalf("合法暴露面配置应通过: %v", err)
	}
	if !c.PaseoExposureEnabled || c.PaseoDomainSuffix != "lorelum.com" || c.PaseoVhostListen != "10.42.0.1:8091" {
		t.Fatalf("配置未生效: %+v", c)
	}
}

func TestLoadPaseoExposureRequiresKubernetes(t *testing.T) {
	// 未配置 K8s（stdio 默认）而启用暴露面 → fail-closed
	t.Setenv("CONTROL_PLANE_PASEO_EXPOSURE_ENABLED", "true")
	t.Setenv("CONTROL_PLANE_PASEO_DOMAIN_SUFFIX", "lorelum.com")
	t.Setenv("CONTROL_PLANE_PASEO_VHOST_LISTEN", "10.42.0.1:8091")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "Kubernetes") {
		t.Fatalf("无 K8s 配置启用暴露面应报错, got %v", err)
	}
}

func TestLoadPaseoExposureRejectsInvalid(t *testing.T) {
	cases := []struct {
		name   string
		suffix string
		listen string
	}{
		{"空域后缀", "", "10.42.0.1:8091"},
		{"单标签后缀", "lorelum", "10.42.0.1:8091"},
		{"非法字符后缀", "lorel_um.com", "10.42.0.1:8091"},
		{"通配监听 0.0.0.0", "lorelum.com", "0.0.0.0:8091"},
		{"通配监听 IPv6", "lorelum.com", "[::]:8091"},
		{"无 host 监听", "lorelum.com", ":8091"},
		{"无端口", "lorelum.com", "10.42.0.1"},
		{"localhost 非字面量", "lorelum.com", "localhost:8091"}, // review S2：bind 能成但 Endpoints 不认
		{"主机名非字面量", "lorelum.com", "node1.internal:8091"},   // 同上
	}
	for _, tc := range cases {
		setPaseoExposureEnv(t)
		t.Setenv("CONTROL_PLANE_PASEO_DOMAIN_SUFFIX", tc.suffix)
		t.Setenv("CONTROL_PLANE_PASEO_VHOST_LISTEN", tc.listen)
		if _, err := Load(); err == nil {
			t.Fatalf("%s 应被拒绝（suffix=%q listen=%q）", tc.name, tc.suffix, tc.listen)
		}
	}
}

func TestLoadPaseoExposureEnabledInvalidBool(t *testing.T) {
	t.Setenv("CONTROL_PLANE_PASEO_EXPOSURE_ENABLED", "yes-please")
	if _, err := Load(); err == nil {
		t.Fatal("非法布尔值应显式报错（fail-closed）")
	}
}
