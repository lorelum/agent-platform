package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/lorelum/agent-platform/internal/storage"
)

func TestConfigureWorkerImageOffline(t *testing.T) {
	// Invalid service env would fail config.Load; this command never consults it.
	t.Setenv("CONTROL_PLANE_RUNTIME_TRANSPORT", "invalid")
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "offline.db")
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	o := registerWorkerImageFlags(fs)
	if err := fs.Parse([]string{"--configure-worker-image=codex", "--image-repository=ghcr.io/example/codex-worker", "--image-tag=baseline-v2.15", "--db=" + path}); err != nil {
		t.Fatal(err)
	}
	if !o.requested() {
		t.Fatal("offline mode not selected")
	}
	var output bytes.Buffer
	for range 2 {
		if err := configureWorkerImage(ctx, o, &output); err != nil {
			t.Fatal(err)
		}
	}
	o.tag = "baseline-v2.16"
	if err := configureWorkerImage(ctx, o, &output); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("implicit overwrite: %v", err)
	}
	o.overwrite = true
	if err := configureWorkerImage(ctx, o, &output); err != nil {
		t.Fatal(err)
	}
	s, err := storage.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.GetFrameworkImage(ctx, "codex")
	if err != nil || got.Tag != "baseline-v2.16" {
		t.Fatalf("image: %+v %v", got, err)
	}
	if err := validateWorkerImages(ctx, s); err != nil {
		t.Fatal(err)
	}
	if output.Len() == 0 {
		t.Fatal("no result printed")
	}
}

func TestConfigureWorkerImageRejectsIncompleteInputBeforeDBOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "must-not-exist.db")
	for _, o := range []*workerImageOptions{{db: path}, {db: path, framework: "codex", repository: "bad", tag: "latest"}} {
		if err := configureWorkerImage(context.Background(), o, &bytes.Buffer{}); err == nil {
			t.Fatal("invalid command accepted")
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("invalid input opened DB: %v", err)
		}
	}
}

func TestWorkerImageStartupValidation(t *testing.T) {
	ctx := context.Background()
	s, err := storage.Open(ctx, filepath.Join(t.TempDir(), "validate.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := validateWorkerImages(ctx, s); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("missing default accepted: %v", err)
	}
	if err := s.CreateFrameworkImage(ctx, &storage.FrameworkImage{Framework: "codex", Repository: "ghcr.io/example/codex-worker", Tag: "baseline-v2.15"}); err != nil {
		t.Fatal(err)
	}
	if err := validateWorkerImages(ctx, s); err != nil {
		t.Fatal(err)
	}
}

func TestExplicitEmptyOfflineFlagDoesNotStartService(t *testing.T) {
	fs := flag.NewFlagSet("empty", flag.ContinueOnError)
	o := registerWorkerImageFlags(fs)
	if err := fs.Parse([]string{"--configure-worker-image="}); err != nil {
		t.Fatal(err)
	}
	if !o.requested() {
		t.Fatal("explicit empty offline command silently selected service")
	}
	if err := configureWorkerImage(context.Background(), o, &bytes.Buffer{}); err == nil {
		t.Fatal("empty command accepted")
	}
}

func TestStartupRejectsLegacyContainerWithoutFrameworkMapping(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy-reference.db")
	store, err := storage.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.CreateFrameworkImage(ctx, &storage.FrameworkImage{Framework: "codex", Repository: "ghcr.io/example/codex-worker", Tag: "baseline-v2.15"}); err != nil {
		t.Fatal(err)
	}
	// Simulate a historical registered framework during the initial migration;
	// current registration APIs correctly refuse creating this orphan.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO containers(id,name,framework,status) VALUES('legacy-pi','legacy-pi','pi','released')`); err != nil {
		t.Fatal(err)
	}
	if err := validateWorkerImages(ctx, store); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("legacy reference admitted without mapping: %v", err)
	}
	if err := store.CreateFrameworkImage(ctx, &storage.FrameworkImage{Framework: "pi", Repository: "ghcr.io/example/pi-worker", Tag: "baseline-v2.15"}); err != nil {
		t.Fatal(err)
	}
	if err := validateWorkerImages(ctx, store); err != nil {
		t.Fatal(err)
	}
}
