package codex

import (
	"embed"
	"encoding/json"
	"fmt"
)

//go:embed defaults/*
var defaultFiles embed.FS

// Config contains prepared native Codex configuration bytes, without cluster or storage types.
type Config struct {
	ConfigTOML       string
	ModelCatalogJSON string
}

// DefaultConfig 返回与 deploy/baseline/config 对齐的 Codex 原生基础配置。
// baseline 变更时必须同步更新 internal/controlplane/native/codex/defaults/ 下的 embed 副本。
func DefaultConfig() Config {
	read := func(name string) string {
		data, err := defaultFiles.ReadFile("defaults/" + name)
		if err != nil {
			panic(fmt.Sprintf("read embedded default %s: %v", name, err))
		}
		return string(data)
	}
	return Config{
		ConfigTOML:       read("codex-config.toml"),
		ModelCatalogJSON: read("model-catalog.json"),
	}
}

// PrepareConfig renders native Codex bytes from the bound catalog profile. An
// absent profile uses the pinned defaults; an explicitly bound invalid profile
// fails closed (no silent fallback to baseline).
func PrepareConfig(catalogData *string) (Config, error) {
	config := DefaultConfig()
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

// ValidateCatalogJSON 判定 ConfigMap 中 model catalog 内容可否解析：空串允许
// （该键可缺省），非空必须是合法 JSON。仅语法判定，不校验模型条目 schema
// （条目语义由 catalog profile 全深度校验负责）。
func ValidateCatalogJSON(raw string) error {
	if raw == "" {
		return nil
	}
	if !json.Valid([]byte(raw)) {
		return fmt.Errorf("%w: model catalog 不是合法 JSON", ErrInvalidSpec)
	}
	return nil
}
