package omp

import (
	"errors"
	"strings"
	"testing"
)

func TestMergeModelsRedactsProviderModelAndOverrideHeaders(t *testing.T) {
	input := `# native comments must survive
providers:
  main:
    baseUrl: https://api.example.test/v1
    api: openai-completions
    apiKey: synthetic-provider-credential
    headers:
      X-Api-Key: header-secret
    models:
      - id: m1
        headers:
          Authorization: Bearer model-header
    modelOverrides:
      m2:
        headers:
          x-custom: override-secret
futureSetting: retained
`
	masked, values, err := MergeModelsYAML(input, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"synthetic-provider-credential", "header-secret", "Bearer model-header", "override-secret"} {
		if strings.Contains(masked, secret) {
			t.Fatalf("masked YAML leaked %q:\n%s", secret, masked)
		}
	}
	if !strings.Contains(masked, RedactionSentinel) || !strings.Contains(masked, "# native comments must survive") || !strings.Contains(masked, "futureSetting") {
		t.Fatalf("redaction lost sentinel/comment/unknown fields:\n%s", masked)
	}
	if len(values) != 4 {
		t.Fatalf("values=%v", values)
	}
	exact, err := RenderModelsYAML(masked, values)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"synthetic-provider-credential", "header-secret", "Bearer model-header", "override-secret"} {
		if !strings.Contains(exact, secret) {
			t.Fatalf("rendered YAML lost %q:\n%s", secret, exact)
		}
	}
	if !strings.Contains(exact, "# native comments must survive") {
		t.Fatal("render lost comments")
	}
}

func TestMergeModelsSentinelPreservesAndClears(t *testing.T) {
	edit := "providers:\n  main:\n    baseUrl: https://api.example.test/v1\n    apiKey: " + RedactionSentinel + "\n"
	stored := map[string]string{"providers.main.apiKey": "kept-secret"}
	masked, values, err := MergeModelsYAML(edit, stored)
	if err != nil || values["providers.main.apiKey"] != "kept-secret" || !strings.Contains(masked, RedactionSentinel) {
		t.Fatalf("preserve: %v %v %s", values, err, masked)
	}
	if _, _, err := MergeModelsYAML(edit, nil); !errors.Is(err, ErrUnknownSentinel) {
		t.Fatalf("unknown sentinel admitted: %v", err)
	}
	cleared := "providers:\n  main:\n    baseUrl: https://api.example.test/v1\n    apiKey: \"\"\n"
	masked, values, err = MergeModelsYAML(cleared, stored)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := values["providers.main.apiKey"]; ok || strings.Contains(masked, RedactionSentinel) {
		t.Fatalf("clear failed: values=%v masked=%s", values, masked)
	}
}

func TestConfigRejectsPlatformCredentials(t *testing.T) {
	for _, body := range []string{
		"providers:\n  x:\n    apiKey: secret\n",
		"modelRoles:\n  default: m1\n  headers:\n    Authorization: x\n",
		"nested:\n  token: secret\n",
	} {
		if err := ValidateConfigYAML(body); !errors.Is(err, ErrPlatformCredential) {
			t.Fatalf("credential config admitted: %q %v", body, err)
		}
	}
	if err := ValidateConfigYAML("extendedContext: true\ncompaction:\n  thresholdTokens: 300000\n"); err != nil {
		t.Fatal(err)
	}
}

func TestValidateModelsRejectsMalformedProviders(t *testing.T) {
	for _, raw := range []string{
		"providers: not-a-mapping\n",
		"providers:\n  - id: main\n    baseUrl: https://x\n",
		"providers:\n  main: not-a-provider\n",
		"providers:\n  main: {baseUrl: https://x}\n  main: {baseUrl: https://y}\n",
	} {
		if err := ValidateModelsYAML(raw); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid provider shape admitted: %v", err)
		}
		if _, _, err := MergeModelsYAML(raw, nil); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid editor provider shape admitted: %v", err)
		}
		if _, err := RenderModelsYAML(raw, nil); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid stored provider shape admitted: %v", err)
		}
	}
}

func TestNativeProviderMappingValidation(t *testing.T) {
	for _, raw := range []string{
		"providers: {}\n",
		"providers:\n  main:\n    baseUrl: https://api.example.test/v1\n    api: openai-completions\n    auth: none\n    models:\n      - id: example-model\n        contextWindow: 400000\n        maxTokens: 16384\n",
	} {
		if err := ValidateModelsYAML(raw); err != nil {
			t.Fatalf("native mapping rejected: %v", err)
		}
	}
}
