package omp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// SecretStore separates platform-native YAML from cluster credential storage.
// Implementations own exact Secret naming/labels; callers never see plaintext in
// ordinary storage.
type SecretStore interface {
	// GetProfileSecrets returns stored credential values keyed by YAML path; a
	// missing Secret is an empty map, not an error.
	GetProfileSecrets(ctx context.Context, configID string) (map[string]string, error)
	// PutProfileSecrets replaces the value map; an empty map removes the Secret.
	PutProfileSecrets(ctx context.Context, configID string, values map[string]string) error
	DeleteProfileSecrets(ctx context.Context, configID string) error

	// EnsureInstanceModels creates the instance-owned models.yml Secret when
	// absent. An existing Secret must match data byte-for-byte; otherwise it is a
	// conflict (never silently replaced). created reports whether data was written.
	EnsureInstanceModels(ctx context.Context, containerID string, data []byte) (created bool, err error)
	// WriteInstanceModels explicitly replaces the instance-owned models.yml.
	WriteInstanceModels(ctx context.Context, containerID string, data []byte) error
	// ReadInstanceModels reads the exact accepted models.yml bytes.
	ReadInstanceModels(ctx context.Context, containerID string) ([]byte, error)
	// DeleteInstanceModels removes only a Secret created by this caller. It is
	// used to roll back partial acceptance.
	DeleteInstanceModels(ctx context.Context, containerID string) error
}

var (
	// ErrSecretMissing means the instance-owned Secret required by the fixed
	// snapshot is absent.
	ErrSecretMissing = errors.New("omp: instance models secret missing")
	// ErrSecretConflict means the Secret content or ownership differs from the
	// accepted snapshot.
	ErrSecretConflict = errors.New("omp: instance models secret conflict")
)

// EncodeSecretValues serializes credential values (Secret payload only).
func EncodeSecretValues(values map[string]string) ([]byte, error) {
	if len(values) == 0 {
		return []byte("{}"), nil
	}
	raw, err := json.Marshal(values)
	if err != nil {
		return nil, fmt.Errorf("omp: encode credential values: %w", err)
	}
	return raw, nil
}

// DecodeSecretValues parses a Secret payload; empty content is an empty map.
func DecodeSecretValues(raw []byte) (map[string]string, error) {
	if len(raw) == 0 {
		return map[string]string{}, nil
	}
	var values map[string]string
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, fmt.Errorf("omp: decode credential values: %w", err)
	}
	if values == nil {
		values = map[string]string{}
	}
	return values, nil
}
