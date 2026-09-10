package config

import (
	"strings"
	"testing"
)

// 用 t.Setenv 隔离 env（自动恢复），测 env 覆盖与默认值。
func TestLoadDefaults(t *testing.T) {
	// 清掉相关 env 测默认
	for _, k := range []string{"CONTROL_PLANE_LISTEN", "CONTROL_PLANE_DB", "CONTROL_PLANE_LOG_LEVEL", "CONTROL_PLANE_GATEWAY_ADMIN_URL", "CONTROL_PLANE_GATEWAY_DATA_URL", "CONTROL_PLANE_GATEWAY_ADMIN_TOKEN"} {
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
	t.Setenv("CONTROL_PLANE_GATEWAY_ADMIN_URL", "http://gateway-admin-v2:8081/admin?token=bad")
	if _, err := Load(); err == nil {
		t.Fatal("invalid gateway URL should fail")
	}
}
