package codex

import (
	"encoding/json"
	"fmt"
)

// DecodeCatalogActivation rejects legacy command-only success responses.
func DecodeCatalogActivation(raw json.RawMessage, expectedSHA string) (bool, error) {
	var res struct {
		Restarted     bool   `json:"restarted"`
		CatalogSHA256 string `json:"catalogSHA256"`
		Verification  string `json:"verification"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return false, fmt.Errorf("unmarshal reload-catalog result: %w", err)
	}
	if res.CatalogSHA256 != expectedSHA || res.Verification != "paseo-model-list" || !res.Restarted {
		return false, fmt.Errorf("catalog activation unconfirmed (old or incompatible worker); Pod preserved")
	}
	return res.Restarted, nil
}
