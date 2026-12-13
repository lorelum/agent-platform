package usecase_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
)

func TestCreateReplaySurvivesDependencyChanges(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	creator, _ := newLifecycleServices(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	request := usecase.CreateRequest{Name: "fixed", Framework: "codex", Agents: []string{"codex"}, GitHubConfigID: fixtureGitHubConfigID, LarkConfigID: fixtureLarkConfigID, CatalogProfileID: fixtureCatalogProfileID, IdempotencyKey: "create-fixed", RequestHash: "original-request"}
	accepted, replay, err := creator.Submit(ctx, request)
	if err != nil || replay {
		t.Fatalf("accept: %+v %v %v", accepted, replay, err)
	}
	waitForStatus(t, store, accepted.ID, "running")
	candidate := fixtureCombination()
	candidate.Base.Tag = "baseline-v9.0"
	candidate.Agents["codex"] = environment.ResidentImage{Repository: "ghcr.io/example/other-codex-assets", Tag: "baseline-v9.1"}
	if err := store.SetResidentCandidate(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	// Restarted CP has no supply dependency. Replaying already accepted work must
	// still return its original instance, before checking any mutable dependency.
	restarted, _ := newLifecycleServices(store, nil, nil, nil, lifecycleConfig(), nil, func(d *usecase.CreatorDeps) {
		d.GitHub = nil
		d.ResponsesUpstream = func(context.Context) (string, error) {
			return "", errors.New("gateway unavailable after acceptance")
		}
	})
	got, replay, err := restarted.Submit(ctx, request)
	if err != nil || !replay || got.ID != accepted.ID {
		t.Fatalf("replay: %+v %v %v", got, replay, err)
	}
	var refs environment.K8sRefs
	if err := json.Unmarshal([]byte(got.K8sRefsJSON), &refs); err != nil {
		t.Fatal(err)
	}
	if refs.Combination == nil || refs.Combination.Base.Tag != "baseline-v2.15" || refs.Combination.Agents["codex"].Tag != "baseline-v2.15" {
		t.Fatalf("accepted target changed: %+v", refs.Combination)
	}
	request.RequestHash = "different"
	if _, _, err := restarted.Submit(ctx, request); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("different replay admitted: %v", err)
	}
}
