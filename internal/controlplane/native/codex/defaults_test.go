package codex

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultConfigIsPopulated(t *testing.T) {
	projection := DefaultConfig()
	var catalog struct {
		Models []struct {
			Slug string `json:"slug"`
		} `json:"models"`
	}
	if err := json.Unmarshal([]byte(projection.ModelCatalogJSON), &catalog); err != nil {
		t.Fatal(err)
	}
	if len(catalog.Models) != 1 || catalog.Models[0].Slug != "deepseek/deepseek-v4-flash" {
		t.Fatal("default catalog must contain the fallback default model")
	}
	for _, required := range []string{`model_provider = "gateway"`, `model_catalog_json = "/etc/codex-config/model-catalog.json"`} {
		if !strings.Contains(projection.ConfigTOML, required) {
			t.Fatalf("default codex-config.toml missing required setting %q", required)
		}
	}
	for _, removed := range []string{"multi_agent", `web_search = "disabled"`, "model = ", "model_reasoning_effort = "} {
		if strings.Contains(projection.ConfigTOML, removed) {
			t.Fatalf("default codex-config.toml must not contain removed setting %q", removed)
		}
	}
	baseline, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "deploy", "baseline", "config", "codex-config.toml"))
	if err != nil {
		t.Fatalf("read baseline codex-config.toml: %v", err)
	}
	if string(baseline) != projection.ConfigTOML {
		t.Fatal("deploy/baseline/config/codex-config.toml and embedded defaults copy diverged")
	}
}

func TestPrepareConfig(t *testing.T) {
	defaults := DefaultConfig()
	got, err := PrepareConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != defaults {
		t.Fatal("unbound profile must preserve native defaults")
	}
	profile := `{"entries":[{"displayName":"Selected","model":"selected","contextWindow":1000,"reasoningLevels":["high","low"],"defaultReasoning":"low"}]}`
	got, err = PrepareConfig(&profile)
	if err != nil {
		t.Fatal(err)
	}
	var catalog struct {
		Models []struct {
			Slug             string `json:"slug"`
			DefaultReasoning string `json:"default_reasoning_level"`
		} `json:"models"`
	}
	if err := json.Unmarshal([]byte(got.ModelCatalogJSON), &catalog); err != nil {
		t.Fatal(err)
	}
	if len(catalog.Models) != 1 || catalog.Models[0].Slug != "selected" || catalog.Models[0].DefaultReasoning != "low" {
		t.Fatalf("native profile not rendered: %s", got.ModelCatalogJSON)
	}
	if got.ConfigTOML != defaults.ConfigTOML {
		t.Fatal("catalog selection must not rewrite the TOML config")
	}
}

func TestPrepareConfigRejectsBoundInvalidProfile(t *testing.T) {
	for _, data := range []string{"", `{}`, `not-json`, `{"entries":[{"displayName":"x","model":"m","contextWindow":0,"reasoningLevels":["low"]}]}`, `{"entries":[{"displayName":"x","model":"m","contextWindow":1,"reasoningLevels":["low"],"defaultReasoning":"high"}]}`} {
		got, err := PrepareConfig(&data)
		if !errors.Is(err, ErrInvalidSpec) {
			t.Fatalf("bound profile %q: expected native invalid-spec error, got %v", data, err)
		}
		if got != (Config{}) {
			t.Fatal("invalid bound profile must not return fallback bytes")
		}
	}
}
