package codex

import (
	"encoding/json"
	"testing"
)

func TestDecodeCatalogActivation(t *testing.T) {
	sha := "expected-hash"
	good := json.RawMessage(`{"restarted":true,"catalogSHA256":"expected-hash","verification":"paseo-model-list"}`)
	if restarted, err := DecodeCatalogActivation(good, sha); err != nil || !restarted {
		t.Fatalf("confirmed result: %v %v", restarted, err)
	}
	for _, raw := range []string{`{bad`, `{}`, `{"restarted":true}`, `{"restarted":false}`, `{"restarted":true,"catalogSHA256":"wrong","verification":"paseo-model-list"}`} {
		if _, err := DecodeCatalogActivation(json.RawMessage(raw), sha); err == nil {
			t.Fatalf("old/malformed/unconfirmed result accepted: %s", raw)
		}
	}
}
