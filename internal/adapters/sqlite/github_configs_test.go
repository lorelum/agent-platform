package sqlite

import (
	"context"
	"errors"
	apperr "github.com/lorelum/agent-platform/internal/apperr"
	connections "github.com/lorelum/agent-platform/internal/assembly/connections"
	controlplane "github.com/lorelum/agent-platform/internal/controlplane"
	environment "github.com/lorelum/agent-platform/internal/environment"
	"testing"
)

func TestGitHubSelectionPinnedWithWorkerAndDeletionGuard(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	profile := connections.GitHubConfig{ID: "github-000000000001", Name: "shared", AccountID: 123, Login: "fixture", SecretName: "github-000000000001-oauth"}
	if err := store.CreateGitHubConfig(ctx, profile); err != nil {
		t.Fatal(err)
	}
	candidate, err := store.GetResidentCandidate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	input := &controlplane.CreateEnvironmentInput{Container: environment.Container{ID: "ctr-selected", Name: "selected", Framework: "codex"}, ResidentAgents: []string{"codex"}, GitHubConfigID: profile.ID}
	if _, _, err := store.CreateContainerIdempotent(ctx, input, "selected", "hash", 0); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("old candidate accepted authorization: %v", err)
	}
	if _, err := store.GetContainer(ctx, input.Container.ID); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatal("rejected create left a worker")
	}
	candidate.GHVersion = "2.97.0"
	if err = store.SetResidentCandidate(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"ctr-first", "ctr-second"} {
		_, _, err = store.CreateContainerIdempotent(ctx, &controlplane.CreateEnvironmentInput{Container: environment.Container{ID: id, Name: id, Framework: "codex"}, ResidentAgents: []string{"codex"}, GitHubConfigID: profile.ID}, id, id, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err = store.DeleteGitHubConfig(ctx, profile.ID); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("referenced config deleted: %v", err)
	}
	if err = store.DeleteContainer(ctx, "ctr-first"); err != nil {
		t.Fatal(err)
	}
	if selected, err := store.ContainerGitHubConfig(ctx, "ctr-second"); err != nil || selected != profile.ID {
		t.Fatal("purge changed another worker selection")
	}
	if err = store.DeleteGitHubConfig(ctx, profile.ID); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("remaining reference did not guard deletion")
	}
	if err = store.SetContainerStatus(ctx, "ctr-second", "running"); err != nil {
		t.Fatal(err)
	}
	if err = store.SelectGitHubConfig(ctx, "ctr-second", "", 99); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("stale revision changed selection")
	}
	if err = store.SelectGitHubConfig(ctx, "ctr-second", "", 0); err != nil {
		t.Fatal(err)
	}
	if err = store.DeleteGitHubConfig(ctx, profile.ID); err != nil {
		t.Fatal(err)
	}
}
