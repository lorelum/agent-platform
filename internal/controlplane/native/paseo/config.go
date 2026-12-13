package paseo

import (
	"embed"
	"encoding/json"
	"fmt"
)

//go:embed defaults/*
var defaultFiles embed.FS

// DefaultConfig 返回与 deploy/baseline/config/paseo-config.json 对齐的 Paseo
// daemon 配置模板（daemon 首启初始化内容）。baseline 变更时必须同步更新
// internal/controlplane/native/paseo/defaults/ 下的 embed 副本。
func DefaultConfig() string {
	data, err := defaultFiles.ReadFile("defaults/paseo-config.json")
	if err != nil {
		panic(fmt.Sprintf("read embedded default paseo-config.json: %v", err))
	}
	return string(data)
}

// WithHostnames replaces daemon.hostnames and preserves the rest of the legacy config.
func WithHostnames(configJSON string, hostnames []string) (string, error) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(configJSON), &doc); err != nil {
		return "", fmt.Errorf("parse paseo-config.json: %w", err)
	}
	daemon, ok := doc["daemon"].(map[string]any)
	if !ok {
		return "", fmt.Errorf("paseo-config.json 缺 daemon 对象（形态意外，fail-closed 不静默跳过）")
	}
	daemon["hostnames"] = hostnames
	out, err := json.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("marshal paseo-config.json: %w", err)
	}
	return string(out), nil
}

// ValidateConfigJSON checks the legacy daemon configuration read during adoption.
// The ConfigMap key is optional, but a nonempty value must be valid JSON.
func ValidateConfigJSON(raw string) error {
	if raw == "" {
		return nil
	}
	if !json.Valid([]byte(raw)) {
		return fmt.Errorf("paseo-config.json 不是合法 JSON")
	}
	return nil
}
