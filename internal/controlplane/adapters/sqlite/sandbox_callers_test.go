package sqlite

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

func TestSandboxCallerBootstrapAndRotation(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sandbox.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	old, next := sha256.Sum256([]byte(rand.Text())), sha256.Sum256([]byte(rand.Text()))
	seed := sandbox.CallerSeed{CallerPolicy: sandbox.CallerPolicy{CallerID: "batch", MaxActive: 2, MaxQueued: 3}, Digests: [][32]byte{old, next}}
	load := func() ([]sandbox.CallerSeed, error) { return []sandbox.CallerSeed{seed}, nil }
	if err := s.BootstrapSandboxCallers(ctx, load, next); err == nil {
		t.Fatal("management token reused")
	}
	if id, err := s.AuthenticateSandboxCaller(ctx, old); err != nil || id != "" {
		t.Fatal("partial import")
	}
	if err := s.BootstrapSandboxCallers(ctx, load); err != nil {
		t.Fatal(err)
	}
	for _, d := range seed.Digests {
		if id, err := s.AuthenticateSandboxCaller(ctx, d); err != nil || id != "batch" {
			t.Fatal("lost migrated key")
		}
	}
	c, err := s.GetSandboxCaller(ctx, "batch")
	if err != nil || len(c.KeyIDs) != 2 {
		t.Fatalf("migrated keys: %v", err)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, _, err := s.ChangeSandboxCaller(ctx, sandbox.CallerChange{CallerID: "batch", Revision: c.Revision, RevokeKeyID: c.KeyIDs[0]})
			results <- err
		}()
	}
	a, b := <-results, <-results
	if a != nil && b == nil {
		a, b = b, a
	}
	if a != nil || !errors.Is(b, sandbox.ErrCallerConflict) {
		t.Fatalf("concurrent writes: %v, %v", a, b)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.BootstrapSandboxCallers(ctx, load); err != nil {
		t.Fatal(err)
	}
	if id, err := reopened.AuthenticateSandboxCaller(ctx, old); err != nil || id != "" {
		t.Fatal("stale input revived revoked key")
	}
	if id, err := reopened.AuthenticateSandboxCaller(ctx, next); err != nil || id != "batch" {
		t.Fatal("lost retained key")
	}
	if err := reopened.BootstrapSandboxCallers(ctx, load, next); err == nil {
		t.Fatal("rotated management credential overlaps caller")
	}
}
