package main

import (
	"net/netip"
	"testing"
)

// loadConfig 矩阵注入语义（评审 R3 F1）：static 是显式选择的本地冒烟源，
// 自动使用 Permissive 矩阵（localhost/httptest 随机端口在生产矩阵下必然
// fail-closed）；k8s 恒为生产矩阵，不存在把生产模式切到 Permissive 的 env。
func TestLoadConfigStaticSourceUsesPermissiveMatrix(t *testing.T) {
	t.Setenv(envSecretSource, "static")
	// 127.0.0.1:53821 双违生产矩阵（环回 literal + 非 3000 端口）——锁定
	// static 源放宽，否则本地冒烟入口不可用
	t.Setenv(envStaticBaseURL, "http://127.0.0.1:53821")
	t.Setenv(envStaticAPIKey, "dev-key")
	t.Setenv(envStaticAdminTok, "dev-admin")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("static 源应成功: %v", err)
	}
	if !cfg.matrix.Permissive {
		t.Fatal("static 源应为 Permissive 矩阵（本地冒烟）")
	}
	if cfg.matrix.LegacyNodeIP.IsValid() {
		t.Fatal("static 源不应注入节点 IP（与部署形态无关）")
	}
}

func TestLoadConfigK8sSourceKeepsProductionMatrix(t *testing.T) {
	t.Setenv(envSecretSource, "k8s")
	// http API 地址避免构造期读集群 CA（本用例只测矩阵注入，不碰网络/文件）
	t.Setenv(envK8sAPI, "http://kubernetes.default.svc")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("k8s 源应成功: %v", err)
	}
	if cfg.matrix.Permissive {
		t.Fatal("k8s 源不得使用 Permissive 矩阵")
	}
	if cfg.matrix.LegacyNodeIP.IsValid() {
		t.Fatal("未注入节点 IP 时应为零值")
	}
}

func TestLoadConfigLegacyNodeIPFailClosed(t *testing.T) {
	t.Setenv(envSecretSource, "k8s")
	t.Setenv(envK8sAPI, "http://kubernetes.default.svc")

	for _, val := range []string{
		"not-an-ip",       // 非 IP 文本
		"::1",             // IPv6（IPv4-only）
		"10.0.0.5:3000",   // 带端口（非裸地址）
		"::ffff:10.0.0.5", // IPv4-mapped IPv6
	} {
		t.Setenv(envLegacyNodeIP, val)
		if _, err := loadConfig(); err == nil {
			t.Errorf("%s=%q 应 fail-closed", envLegacyNodeIP, val)
		}
	}

	t.Setenv(envLegacyNodeIP, "10.0.0.5")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("合法节点 IP 应成功: %v", err)
	}
	if got := cfg.matrix.LegacyNodeIP; !got.IsValid() || got != netip.MustParseAddr("10.0.0.5") {
		t.Fatalf("LegacyNodeIP: %v", got)
	}
}
