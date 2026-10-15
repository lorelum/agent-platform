package codex

import (
	"embed"
	"fmt"
)

//go:embed defaults/*
var defaultFiles embed.FS

// Config contains prepared resident configuration bytes, without cluster or storage types.
type Config struct {
	ConfigTOML        string
	ModelCatalogJSON  string
	PaseoConfigJSON   string
	DesiredConfigJSON string
}

// DefaultConfig 返回与 deploy/baseline/config 对齐的基础配置。
// M2-f 接入动态投影后，这些文件仅作为 fallback；baseline 变更时必须同步更新
// internal/agents/codex/defaults/ 下的 embed 副本。
func DefaultConfig() Config {
	read := func(name string) string {
		data, err := defaultFiles.ReadFile("defaults/" + name)
		if err != nil {
			panic(fmt.Sprintf("read embedded default %s: %v", name, err))
		}
		return string(data)
	}
	return Config{
		ConfigTOML:        read("codex-config.toml"),
		ModelCatalogJSON:  read("model-catalog.json"),
		PaseoConfigJSON:   read("paseo-config.json"),
		DesiredConfigJSON: "{}",
	}
}

// PrepareConfig renders native bytes from platform-provided values. An absent
// profile uses the pinned defaults; an explicitly bound invalid profile fails.
func PrepareConfig(desiredJSON string, catalogData *string) (Config, error) {
	config := DefaultConfig()
	config.DesiredConfigJSON = desiredJSON
	if catalogData == nil {
		return config, nil
	}
	entries, err := ParseCatalogEntries(*catalogData)
	if err != nil {
		return Config{}, err
	}
	config.ModelCatalogJSON, err = RenderModelCatalog(config.ModelCatalogJSON, entries)
	if err != nil {
		return Config{}, err
	}
	return config, nil
}
