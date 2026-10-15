package paseo

import (
	"encoding/json"
	"testing"
)

func TestIdentity(t *testing.T) {
	first, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if string(first) == string(second) {
		t.Fatal("identities repeated")
	}
	if err := ValidateIdentity(first); err != nil {
		t.Fatal(err)
	}
	var one, two Identity
	if err := json.Unmarshal(first, &one); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(second, &two); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		id   Identity
	}{
		{"version", Identity{Version: 1, PublicKey: one.PublicKey, SecretKey: one.SecretKey}},
		{"wrong_pair", Identity{Version: 2, PublicKey: two.PublicKey, SecretKey: one.SecretKey}},
		{"bad_public", Identity{Version: 2, SecretKey: one.SecretKey}},
		{"bad_secret", Identity{Version: 2, PublicKey: one.PublicKey}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(tc.id)
			if err != nil {
				t.Fatal(err)
			}
			err = ValidateIdentity(data)
			if err == nil || err.Error() != "invalid Paseo v2 identity" {
				t.Fatal("invalid identity was accepted or exposed in error")
			}
		})
	}
	if ValidateIdentity([]byte("{")) == nil {
		t.Fatal("invalid JSON accepted")
	}
}
