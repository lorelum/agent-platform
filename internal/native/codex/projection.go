package codex

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// CatalogProjection reports a worker's file observation and the slugs from that snapshot.
type CatalogProjection struct {
	CatalogSHA256 string            `json:"catalogSHA256"`
	File          ActivationOutcome `json:"file"`
	ModelIDs      []string          `json:"modelIds"`
}

func decodeCatalogProjection(raw json.RawMessage, expectedSHA string) (*CatalogProjection, error) {
	var wire struct {
		CatalogSHA256 string `json:"catalogSHA256"`
		File          struct {
			Status string          `json:"status"`
			Reason json.RawMessage `json:"reason"`
		} `json:"file"`
		ModelIDs []string `json:"modelIds"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil {
		return nil, fmt.Errorf("decode codex catalog projection: %w", err)
	}
	if len(bytes.Trim(raw[dec.InputOffset():], " \t\r\n")) != 0 {
		return nil, fmt.Errorf("decode codex catalog projection: trailing data")
	}
	if wire.CatalogSHA256 != expectedSHA || len(wire.CatalogSHA256) != 64 || strings.Trim(wire.CatalogSHA256, "0123456789abcdef") != "" {
		return nil, fmt.Errorf("codex catalog projection digest mismatch or invalid digest")
	}
	if wire.ModelIDs == nil {
		return nil, fmt.Errorf("missing codex catalog projection modelIds array")
	}

	file := ActivationOutcome{Status: wire.File.Status}
	switch file.Status {
	case "succeeded":
		if wire.File.Reason != nil || len(wire.ModelIDs) == 0 {
			return nil, fmt.Errorf("invalid succeeded codex catalog projection")
		}
		for i, id := range wire.ModelIDs {
			if id == "" || i > 0 && !projectionSlugLess(wire.ModelIDs[i-1], id) {
				return nil, fmt.Errorf("codex catalog projection modelIds must be non-empty, sorted and unique")
			}
		}
	case "unknown", "failed":
		if err := json.Unmarshal(wire.File.Reason, &file.Reason); err != nil {
			return nil, fmt.Errorf("decode codex catalog projection reason: %w", err)
		}
		wantReason := "projection-timeout"
		if file.Status == "failed" {
			wantReason = "invalid-catalog"
		}
		if file.Reason != wantReason || len(wire.ModelIDs) != 0 {
			return nil, fmt.Errorf("invalid non-success codex catalog projection")
		}
	default:
		return nil, fmt.Errorf("invalid codex catalog projection file status")
	}
	return &CatalogProjection{CatalogSHA256: wire.CatalogSHA256, File: file, ModelIDs: wire.ModelIDs}, nil
}

// projectionSlugLess matches JavaScript's default string sort without converting strings to UTF-16.
func projectionSlugLess(a, b string) bool {
	for len(a) > 0 && len(b) > 0 {
		ar, an := utf8.DecodeRuneInString(a)
		br, bn := utf8.DecodeRuneInString(b)
		if ar != br {
			// Supplementary code points start with a surrogate, before U+E000..U+FFFF.
			if ar >= 0xe000 && br >= 0xe000 && (ar >= 0x10000) != (br >= 0x10000) {
				return ar > br
			}
			return ar < br
		}
		a, b = a[an:], b[bn:]
	}
	return len(b) > 0
}
