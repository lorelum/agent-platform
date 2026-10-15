// Package paseo contains Paseo-native identity encoding, independent of cluster APIs.
package paseo

import (
	"crypto/ecdh"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
)

const IdentityFilename = "daemon-keypair.json"
const IdentityHome = "/root/.paseo"
const IdentityPath = IdentityHome + "/" + IdentityFilename

// Identity uses Paseo 0.7.2's v2 NaCl box (X25519) serialization.
type Identity struct {
	Version   int    `json:"v"`
	PublicKey string `json:"publicKeyB64"`
	SecretKey string `json:"secretKeyB64"`
}

func NewIdentity() ([]byte, error) {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate Paseo identity: %w", err)
	}
	return json.Marshal(Identity{Version: 2, PublicKey: base64.StdEncoding.EncodeToString(key.PublicKey().Bytes()), SecretKey: base64.StdEncoding.EncodeToString(key.Bytes())})
}

// Never return parser errors containing credential fragments.
func ValidateIdentity(data []byte) error {
	var id Identity
	invalid := errors.New("invalid Paseo v2 identity")
	if json.Unmarshal(data, &id) != nil || id.Version != 2 {
		return invalid
	}
	public, err := base64.StdEncoding.Strict().DecodeString(id.PublicKey)
	if err != nil || len(public) != 32 {
		return invalid
	}
	secret, err := base64.StdEncoding.Strict().DecodeString(id.SecretKey)
	if err != nil {
		return invalid
	}
	key, err := ecdh.X25519().NewPrivateKey(secret)
	if err != nil || subtle.ConstantTimeCompare(public, key.PublicKey().Bytes()) != 1 {
		return invalid
	}
	return nil
}
