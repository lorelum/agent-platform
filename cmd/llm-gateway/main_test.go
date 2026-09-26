package main

import (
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
}
