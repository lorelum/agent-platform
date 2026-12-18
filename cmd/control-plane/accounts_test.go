package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"path/filepath"
	"strings"
	"testing"
)

func commandPassword(t *testing.T) string {
	t.Helper()
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b[:])
}
func TestAccountCommandsInitializeAndRecoverSeparate(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "accounts.db")
	initial := commandPassword(t)
	var output bytes.Buffer
	handled, err := runAccountCommand(ctx, []string{"accounts-init", "--db", path, "--username", "operator"}, strings.NewReader(initial+"\n"), &output)
	if !handled || err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if strings.Contains(output.String(), initial) {
		t.Fatal("password echoed")
	}
	store, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	service, err := accounts.New(store)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := service.Rename(ctx, mustAdmin(t, service), "renamed")
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = runAccountCommand(ctx, []string{"accounts-init", "--db", path, "--username", "another"}, strings.NewReader(commandPassword(t)), &output)
	if !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("reinitialize: %v", err)
	}
	recovered := commandPassword(t)
	_, err = runAccountCommand(ctx, []string{"accounts-recover", "--db", path}, strings.NewReader(recovered), &output)
	if err != nil {
		t.Fatal(err)
	}
	store, err = sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	service, err = accounts.New(store)
	if err != nil {
		t.Fatal(err)
	}
	user, _, err := service.Authenticate(ctx, "renamed", recovered)
	if err != nil || user.ID != admin.ID {
		t.Fatal("recovery lost renamed administrator")
	}
	if _, _, err = service.Authenticate(ctx, "renamed", initial); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("old password accepted")
	}
	if strings.Contains(output.String(), recovered) {
		t.Fatal("recovery password echoed")
	}
}
func TestAccountCommandsStripUTF8BOMFromStdin(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "accounts-bom.db")
	initial := commandPassword(t)
	var output bytes.Buffer
	handled, err := runAccountCommand(
		ctx,
		[]string{"accounts-init", "--db", path, "--username", "operator"},
		strings.NewReader("\ufeff"+initial+"\r\n"),
		&output,
	)
	if !handled || err != nil {
		t.Fatalf("initialize with UTF-8 BOM: %v", err)
	}
	store, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	service, err := accounts.New(store)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.Authenticate(ctx, "operator", initial); err != nil {
		_ = store.Close()
		t.Fatalf("authenticate plain password after BOM init: %v", err)
	}
	if _, _, err := service.Authenticate(ctx, "operator", "\ufeff"+initial); !errors.Is(err, accounts.ErrUnauthorized) {
		_ = store.Close()
		t.Fatalf("expected BOM-prefixed password to be rejected, got %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// Verify max 72-byte password with 3-byte UTF-8 BOM and CRLF is not truncated.
	maxPassword := strings.Repeat("a", 72)
	if _, err := runAccountCommand(ctx, []string{"accounts-recover", "--db", path}, strings.NewReader("\ufeff"+maxPassword+"\r\n"), &output); err != nil {
		t.Fatalf("recover max-length password with UTF-8 BOM: %v", err)
	}
	store, err = sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	service, err = accounts.New(store)
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if _, _, err := service.Authenticate(ctx, "operator", maxPassword); err != nil {
		_ = store.Close()
		t.Fatalf("authenticate 72-byte password after BOM recover: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// Verify 73-byte password with UTF-8 BOM and CRLF is still rejected (never truncated to 72).
	overMax := strings.Repeat("a", 73)
	if _, err := runAccountCommand(ctx, []string{"accounts-recover", "--db", path}, strings.NewReader("\ufeff"+overMax+"\r\n"), &output); !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("expected 73-byte password with BOM to fail with ErrInvalid, got %v", err)
	}
}
func mustAdmin(t *testing.T, s *accounts.Service) string {
	t.Helper()
	u, err := s.Administrator(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return u.ID
}
