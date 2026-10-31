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
// internal/native/paseo/defaults/ 下的 embed 副本。
func DefaultConfig() string {
	data, err := defaultFiles.ReadFile("defaults/paseo-config.json")
	if err != nil {
		panic(fmt.Sprintf("read embedded default paseo-config.json: %v", err))
	}
	return string(data)
}

// WithHostnames 用 hostnames 整体替换 daemon.hostnames（替换而非追加——默认
// 模板的历史值不残留），map 往返保留其他 daemon 键、顶层键与 provider 数据。
// 输入非法 JSON 或缺 daemon 对象时显式报错（形态意外 fail-closed，不静默
// 跳过）。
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

// ValidateConfigJSON 判定 ConfigMap 中 paseo-config.json 内容可否解析：空串
// 允许（该键可缺省），非空必须是合法 JSON。仅语法判定，不校验 daemon /
// provider schema（hostname 投影时才做形态校验）。
func ValidateConfigJSON(raw string) error {
	if raw == "" {
		return nil
	}
	if !json.Valid([]byte(raw)) {
		return fmt.Errorf("paseo-config.json 不是合法 JSON")
	}
	return nil
}
