package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

func TestConfigureWorkerImageOffline(t *testing.T) {
	// Invalid service env would fail config.Load; this command never consults it.
	t.Setenv("CONTROL_PLANE_LOG_LEVEL", "invalid")
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "offline.db")
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	o := registerWorkerImageFlags(fs)
	if err := fs.Parse([]string{"--configure-worker-image=pi", "--image-repository=ghcr.io/example/pi-worker", "--image-tag=baseline-v2.15", "--db=" + path}); err != nil {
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
	if err := configureWorkerImage(ctx, o, &output); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("implicit overwrite: %v", err)
	}
	o.overwrite = true
	if err := configureWorkerImage(ctx, o, &output); err != nil {
		t.Fatal(err)
	}
	s, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.GetFrameworkImage(ctx, "pi")
	if err != nil || got.Tag != "baseline-v2.16" {
		t.Fatalf("image: %+v %v", got, err)
	}
}

func TestConfigureWorkerImageRejectsIncompleteInputBeforeDBOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "must-not-exist.db")
	for _, o := range []*workerImageOptions{{db: path}, {db: path, framework: "codex", repository: "ghcr.io/example/codex-worker", tag: "baseline-v2.15"}, {db: path, framework: "pi", repository: "bad", tag: "latest"}} {
		if err := configureWorkerImage(context.Background(), o, &bytes.Buffer{}); err == nil {
			t.Fatal("invalid command accepted")
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("invalid input opened DB: %v", err)
		}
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
