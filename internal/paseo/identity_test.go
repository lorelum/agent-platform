package paseo

import (
	"encoding/base64"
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

func TestIdentityBase64(t *testing.T) {
	data, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	var valid Identity
	if err := json.Unmarshal(data, &valid); err != nil {
		t.Fatal(err)
	}
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	for _, field := range []string{"public", "secret"} {
		for _, kind := range []string{"padding_bits", "missing_padding", "space", "crlf"} {
			t.Run(field+"/"+kind, func(t *testing.T) {
				id := valid
				value := &id.PublicKey
				if field == "secret" {
					value = &id.SecretKey
				}
				original := *value
				switch kind {
				case "padding_bits":
					decoded, err := base64.StdEncoding.DecodeString(original)
					if err != nil {
						t.Fatal(err)
					}
					index := 0
					for alphabet[index] != original[42] {
						index++
					}
					*value = original[:42] + string(alphabet[index|1]) + "="
					mutated, err := base64.StdEncoding.DecodeString(*value)
					if err != nil || string(decoded) != string(mutated) {
						t.Fatal("fixture must retain decoded key")
					}
				case "missing_padding":
					*value = original[:43]
				case "space":
					*value = original[:8] + " " + original[8:]
				case "crlf":
					*value = original[:8] + "\r\n" + original[8:]
				}
				input, err := json.Marshal(id)
				if err != nil {
					t.Fatal(err)
				}
				err = ValidateIdentity(input)
				if kind == "crlf" {
					if err != nil {
						t.Fatal("CRLF must remain accepted")
					}
				} else if err == nil || err.Error() != "invalid Paseo v2 identity" {
					t.Fatal("noncanonical identity accepted or error not redacted")
				}
			})
		}
	}
}
