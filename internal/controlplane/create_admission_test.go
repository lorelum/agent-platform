package controlplane_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/adapters/kubernetes/k8stest"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
)

func TestCreationRejectsMissingAuthorizationAndNonActiveCatalog(t *testing.T) {
	upstreamFailure := errors.New("gateway unavailable")
	cases := []struct {
		name   string
		change func(*controlplane.CreateRequest, *controlplane.Creator)
		want   error
	}{
		{"missing GitHub", func(r *controlplane.CreateRequest, _ *controlplane.Creator) { r.GitHubConfigID = "" }, apperr.ErrInvalid},
		{"blank GitHub", func(r *controlplane.CreateRequest, _ *controlplane.Creator) { r.GitHubConfigID = " " }, apperr.ErrInvalid},
		{"missing Lark", func(r *controlplane.CreateRequest, _ *controlplane.Creator) { r.LarkConfigID = "" }, apperr.ErrInvalid},
		{"blank Lark", func(r *controlplane.CreateRequest, _ *controlplane.Creator) { r.LarkConfigID = " " }, apperr.ErrInvalid},
		{"missing Codex profile", func(r *controlplane.CreateRequest, _ *controlplane.Creator) { r.CatalogProfileID = "" }, apperr.ErrInvalid},
		{"blank Codex profile", func(r *controlplane.CreateRequest, _ *controlplane.Creator) { r.CatalogProfileID = " " }, apperr.ErrInvalid},
		{"unknown profile", func(r *controlplane.CreateRequest, _ *controlplane.Creator) { r.CatalogProfileID = "missing" }, apperr.ErrNotFound},
		{"different Responses upstream", func(_ *controlplane.CreateRequest, c *controlplane.Creator) {
			c.SetResponsesUpstream(func(context.Context) (string, error) { return "other", nil })
		}, apperr.ErrConflict},
		{"ambiguous Responses upstream", func(_ *controlplane.CreateRequest, c *controlplane.Creator) {
			c.SetResponsesUpstream(func(context.Context) (string, error) { return "", nil })
		}, apperr.ErrConflict},
		{"upstream read failure", func(_ *controlplane.CreateRequest, c *controlplane.Creator) {
			c.SetResponsesUpstream(func(context.Context) (string, error) { return "", upstreamFailure })
		}, upstreamFailure},
		{"unassociated profile", func(r *controlplane.CreateRequest, _ *controlplane.Creator) { r.CatalogProfileID = "prof-unassociated" }, apperr.ErrConflict},
		{"unknown GitHub", func(r *controlplane.CreateRequest, _ *controlplane.Creator) { r.GitHubConfigID = "github-000000000003" }, apperr.ErrNotFound},
		{"GitHub unavailable", func(_ *controlplane.CreateRequest, c *controlplane.Creator) { c.SetGitHubConfigService(nil) }, connections.ErrUnavailable},
		{"GitHub authorization missing", func(r *controlplane.CreateRequest, _ *controlplane.Creator) { r.GitHubConfigID = "github-000000000002" }, apperr.ErrConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := openLifecycleStore(t)
			seedProfile(t, store, "prof-unassociated")
			if err := store.CreateGitHubConfig(context.Background(), connections.GitHubConfig{ID: "github-000000000002", Name: "unauthorized", AccountID: 456, Login: "other", SecretName: "github-000000000002-oauth"}); err != nil {
				t.Fatal(err)
			}
			creator, _ := newLifecycleServices(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
			request := controlplane.CreateRequest{Name: "rejected", Agents: []string{"codex"}, GitHubConfigID: fixtureGitHubConfigID, LarkConfigID: fixtureLarkConfigID, CatalogProfileID: fixtureCatalogProfileID, IdempotencyKey: "rejected", RequestHash: "request"}
			tc.change(&request, creator)
			if _, _, err := creator.Submit(context.Background(), request); !errors.Is(err, tc.want) {
				t.Fatalf("admission: got %v, want %v", err, tc.want)
			}
			if _, err := store.GetContainerByIdempotencyKey(context.Background(), request.IdempotencyKey); !errors.Is(err, apperr.ErrNotFound) {
				t.Fatalf("rejected request was accepted: %v", err)
			}
		})
	}
}

type delayedReplayLookup struct{}

type replayLookupStore struct {
	controlplane.CreationStore
	missed chan struct{}
	resume <-chan struct{}
}

func (s *replayLookupStore) GetContainerByIdempotencyKey(ctx context.Context, key string) (environment.Container, error) {
	container, err := s.CreationStore.GetContainerByIdempotencyKey(ctx, key)
	if ctx.Value(delayedReplayLookup{}) == true && errors.Is(err, apperr.ErrNotFound) {
		close(s.missed)
		select {
		case <-s.resume:
		case <-ctx.Done():
			return environment.Container{}, ctx.Err()
		}
	}
	return container, err
}

func TestConcurrentCreationReplaysBeforeRevalidatingUpstream(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	store := openLifecycleStore(t)
	_, lifecycle, app := newLifecycleServicesWithConfig(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil, nil, nil, nil)
	resumeLookup := make(chan struct{})
	delayed := &replayLookupStore{CreationStore: store, missed: make(chan struct{}), resume: resumeLookup}
	creator := controlplane.NewCreator(delayed, lifecycle, app, agentconfig.NewCodexService(store), 10)
	fixture := k8stest.NewGitHubFixture(t)
	if err := fixture.Secrets.WriteGitHubToken(ctx, fixtureGitHubConfigID, []byte("synthetic-creation-credential")); err != nil {
		t.Fatal(err)
	}
	creator.SetGitHubConfigService(connections.New(store, fixture.Secrets, nil))
	if err := fixture.LarkSecrets.WriteLarkSecret(ctx, fixtureLarkConfigID, []byte("synthetic-lark-credential")); err != nil {
		t.Fatal(err)
	}
	creator.SetLarkService(connections.NewLark(store, fixture.LarkSecrets, nil))
	upstreamStarted, resumeUpstream := make(chan struct{}), make(chan struct{})
	creator.SetResponsesUpstream(func(ctx context.Context) (string, error) {
		if ctx.Value(delayedReplayLookup{}) == true {
			return "", errors.New("upstream unavailable after acceptance")
		}
		close(upstreamStarted)
		select {
		case <-resumeUpstream:
			return "fixture-responses", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	request := controlplane.CreateRequest{Name: "concurrent", Agents: []string{"codex"}, GitHubConfigID: fixtureGitHubConfigID, LarkConfigID: fixtureLarkConfigID, CatalogProfileID: fixtureCatalogProfileID, IdempotencyKey: "same-key", RequestHash: "same-request"}
	type result struct {
		container environment.Container
		replay    bool
		err       error
	}
	submit := func(ctx context.Context) <-chan result {
		done := make(chan result, 1)
		go func() {
			container, replay, err := creator.Submit(ctx, request)
			done <- result{container, replay, err}
		}()
		return done
	}
	first := submit(ctx)
	select {
	case <-upstreamStarted:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	retry := submit(context.WithValue(ctx, delayedReplayLookup{}, true))
	select {
	case <-delayed.missed:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	close(resumeUpstream)
	var accepted result
	select {
	case accepted = <-first:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if accepted.err != nil || accepted.replay {
		t.Fatalf("first submission: %+v", accepted)
	}
	waitForStatus(t, store, accepted.container.ID, "running")
	close(resumeLookup)
	select {
	case replay := <-retry:
		if replay.err != nil || !replay.replay || replay.container.ID != accepted.container.ID {
			t.Fatalf("accepted request did not replay after upstream changed: %+v", replay)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestCreationRejectsCatalogUpstreamChangedDuringAdmission(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	creator, _ := newLifecycleServices(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	creator.SetResponsesUpstream(func(ctx context.Context) (string, error) {
		profile, err := store.GetCatalogProfile(ctx, fixtureCatalogProfileID)
		if err != nil {
			return "", err
		}
		profile.UpstreamAlias = "other"
		if err := store.UpdateCatalogProfile(ctx, profile.ID, &profile); err != nil {
			return "", err
		}
		return "fixture-responses", nil
	})
	request := controlplane.CreateRequest{Name: "changed-profile", Agents: []string{"codex"}, GitHubConfigID: fixtureGitHubConfigID, LarkConfigID: fixtureLarkConfigID, CatalogProfileID: fixtureCatalogProfileID, IdempotencyKey: "changed-profile", RequestHash: "request"}
	if _, _, err := creator.Submit(ctx, request); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("changed catalog upstream was accepted: %v", err)
	}
	if _, err := store.GetContainerByIdempotencyKey(ctx, request.IdempotencyKey); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("rejected request persisted a container: %v", err)
	}
}
