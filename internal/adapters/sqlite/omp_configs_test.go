package sqlite

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	apperr "github.com/lorelum/agent-platform/internal/apperr"
	agentconfig "github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	controlplane "github.com/lorelum/agent-platform/internal/controlplane"
	environment "github.com/lorelum/agent-platform/internal/environment"
	"path/filepath"
	"strings"
	"testing"
)

func ompFixtureCombination() environment.ResidentCombination {
	return environment.ResidentCombination{
		Base: environment.ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: "baseline-v2.15"},
		Agents: map[string]environment.ResidentImage{
			"codex": {Repository: "ghcr.io/example/codex-assets", Tag: "baseline-v2.15"},
			"omp":   {Repository: "ghcr.io/example/omp-assets", Tag: "baseline-v2.15"},
		},
	}
}

func openOMPStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(context.Background(), filepath.Join(t.TempDir(), "omp.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.SetResidentCandidate(context.Background(), ompFixtureCombination()); err != nil {
		t.Fatal(err)
	}
	return store
}

func maskSHA(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func ompAppliedFixture(t *testing.T, configID string) *agentconfig.AppliedOMPInput {
	t.Helper()
	configYAML := "extendedContext: true\n"
	modelsYAML := "providers:\n  - id: main\n    apiKey: __AGENTPLATFORM_REDACTED__\n"
	return &agentconfig.AppliedOMPInput{
		ConfigID: configID, Version: 1, ConfigYAML: configYAML, ModelsYAML: modelsYAML,
		ConfigSHA256: maskSHA(configYAML), ModelsSHA256: maskSHA("providers:\n  - id: main\n    apiKey: synthetic-exact-credential\n"),
	}
}

func TestOMPConfigCRUDAndVersionBoundary(t *testing.T) {
	ctx := context.Background()
	store := openOMPStore(t)
	profile := &agentconfig.OMPConfig{ID: "omp-dev", Name: "dev", ConfigYAML: "a: 1\n", ModelsYAML: "providers: []\n"}
	if err := store.CreateOMPConfig(ctx, profile); err != nil {
		t.Fatal(err)
	}
	if profile.Version != 1 {
		t.Fatalf("version=%d", profile.Version)
	}
	profile.Name = "renamed"
	profile.ConfigYAML = "a: 2\n"
	if err := store.UpdateOMPConfig(ctx, profile); err != nil {
		t.Fatal(err)
	}
	if profile.Version != 2 {
		t.Fatalf("version=%d", profile.Version)
	}
	list, err := store.ListOMPConfigs(ctx)
	if err != nil || len(list) != 1 || list[0].Name != "renamed" {
		t.Fatalf("list=%+v err=%v", list, err)
	}
	if err := store.DeleteOMPConfig(ctx, "omp-dev"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetOMPConfig(ctx, "omp-dev"); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("deleted profile readable: %v", err)
	}
}

func TestOMPAppliedSnapshotIsFixedAndBlocksProfileDelete(t *testing.T) {
	ctx := context.Background()
	store := openOMPStore(t)
	profile := &agentconfig.OMPConfig{ID: "omp-dev", Name: "dev", ConfigYAML: "a: 1\n", ModelsYAML: "providers:\n  - id: main\n    apiKey: __AGENTPLATFORM_REDACTED__\n"}
	if err := store.CreateOMPConfig(ctx, profile); err != nil {
		t.Fatal(err)
	}
	input := ompAppliedFixture(t, profile.ID)
	container := &controlplane.CreateEnvironmentInput{Container: environment.Container{
		ID: "ctr-omp", Name: "omp", Framework: "codex", Status: "creating", ConfigJSON: "{}"},
		ResidentAgents: []string{"codex", "omp"}, OMPConfig: input}
	if _, _, err := store.CreateContainerIdempotent(ctx, container, "create", "hash", 0); err != nil {
		t.Fatal(err)
	}
	applied, found, err := store.GetAppliedOMPConfig(ctx, container.Container.ID)
	if err != nil || !found {
		t.Fatalf("applied=%+v found=%v err=%v", applied, found, err)
	}
	if applied.ConfigSHA256 != input.ConfigSHA256 || applied.ModelsSHA256 != input.ModelsSHA256 || applied.Version != 1 {
		t.Fatalf("snapshot=%+v", applied)
	}
	if strings.Contains(applied.ModelsYAML, "synthetic-exact-credential") || !strings.Contains(applied.ModelsYAML, "__AGENTPLATFORM_REDACTED__") {
		t.Fatalf("ordinary storage leaked plaintext: %s", applied.ModelsYAML)
	}
	// A later profile edit never mutates the accepted snapshot.
	profile.ConfigYAML = "a: 2\n"
	profile.ModelsYAML = "providers: []\n"
	if err := store.UpdateOMPConfig(ctx, profile); err != nil {
		t.Fatal(err)
	}
	again, _, err := store.GetAppliedOMPConfig(ctx, container.Container.ID)
	if err != nil || again.ConfigYAML != input.ConfigYAML || again.Version != 1 {
		t.Fatalf("snapshot tracked profile: %+v %v", again, err)
	}
	if err := store.DeleteOMPConfig(ctx, profile.ID); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("referenced profile deleted: %v", err)
	}
	var refs environment.K8sRefs
	got, err := store.GetContainer(ctx, container.Container.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(got.K8sRefsJSON), &refs); err != nil {
		t.Fatal(err)
	}
	if refs.VolumeClaims["omp-state"] != "ctr-omp-omp-state" || len(refs.Combination.Agents) != 2 {
		t.Fatalf("target=%+v", refs)
	}
	if err := store.DeleteContainer(ctx, container.Container.ID); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := store.GetAppliedOMPConfig(ctx, container.Container.ID); found {
		t.Fatal("snapshot survived container purge")
	}
	if err := store.DeleteOMPConfig(ctx, profile.ID); err != nil {
		t.Fatalf("shared profile removed by purge or undeletable: %v", err)
	}
}
