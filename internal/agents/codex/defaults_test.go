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
	if len(catalog.Models) != 1 || catalog.Models[0].Slug != "deepseek/deepseek-v4-flash" ||
		!strings.Contains(projection.ConfigTOML, `model = "`+catalog.Models[0].Slug+`"`) {
		t.Fatal("default catalog must contain only the TOML default model")
	}
	for name, embedded := range map[string]string{"codex-config.toml": projection.ConfigTOML, "model-catalog.json": projection.ModelCatalogJSON} {
		baseline, err := os.ReadFile(filepath.Join("../../../deploy/baseline/config", name))
		if err != nil {
			t.Fatal(err)
		}
		if string(baseline) != embedded {
			t.Fatalf("baseline/embed drift: %s", name)
		}
	}
	if projection.ConfigTOML == "" || projection.ModelCatalogJSON == "" || projection.PaseoConfigJSON == "" || projection.DesiredConfigJSON == "" {
		t.Fatalf("default projection has empty field: %+v", projection)
	}
	if !strings.Contains(projection.ConfigTOML, "http://gateway:8080/v1") || !json.Valid([]byte(projection.PaseoConfigJSON)) {
		t.Fatal("embedded defaults are not aligned with expected baseline shape")
	}
}

func TestPrepareConfig(t *testing.T) {
	desired := `{"metadata":{"purpose":"test"}}`
	defaults := DefaultConfig()
	got, err := PrepareConfig(desired, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.ConfigTOML != defaults.ConfigTOML || got.ModelCatalogJSON != defaults.ModelCatalogJSON || got.PaseoConfigJSON != defaults.PaseoConfigJSON || got.DesiredConfigJSON != desired {
		t.Fatal("unbound profile must preserve native defaults and platform desired bytes")
	}
	profile := `{"entries":[{"displayName":"Selected","model":"selected","contextWindow":1000,"reasoningLevels":["high","low"],"defaultReasoning":"low"}]}`
	got, err = PrepareConfig(desired, &profile)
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
	if got.ConfigTOML != defaults.ConfigTOML || got.PaseoConfigJSON != defaults.PaseoConfigJSON || got.DesiredConfigJSON != desired {
		t.Fatal("catalog selection must not rewrite other configuration")
	}
}

func TestPrepareConfigRejectsBoundInvalidProfile(t *testing.T) {
	for _, data := range []string{"", `{}`, `not-json`, `{"entries":[{"displayName":"x","model":"m","contextWindow":0,"reasoningLevels":["low"]}]}`, `{"entries":[{"displayName":"x","model":"m","contextWindow":1,"reasoningLevels":["low"],"defaultReasoning":"high"}]}`} {
		got, err := PrepareConfig("{}", &data)
		if !errors.Is(err, ErrInvalidSpec) {
			t.Fatalf("bound profile %q: expected native invalid-spec error, got %v", data, err)
		}
		if got != (Config{}) {
			t.Fatal("invalid bound profile must not return fallback bytes")
		}
	}
}
