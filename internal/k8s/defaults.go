package k8s

import (
	"embed"
	"fmt"
)

//go:embed defaults/*
var defaultFiles embed.FS

// DefaultConfigProjection 返回与 deploy/baseline/config 对齐的基础配置。
// M2-f 接入动态投影后，这些文件仅作为 fallback；baseline 变更时必须同步更新
// internal/k8s/defaults/ 下的 embed 副本。
func DefaultConfigProjection() ConfigProjection {
	read := func(name string) string {
		data, err := defaultFiles.ReadFile("defaults/" + name)
		if err != nil {
			panic(fmt.Sprintf("read embedded default %s: %v", name, err))
		}
		return string(data)
	}
	return ConfigProjection{
		ConfigTOML:        read("codex-config.toml"),
		ModelCatalogJSON:  read("model-catalog.json"),
		PaseoConfigJSON:   read("paseo-config.json"),
		DesiredConfigJSON: "{}",
	}
}
