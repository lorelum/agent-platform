package controlplane_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane"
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
			request := controlplane.CreateRequest{Name: "rejected", Agents: []string{"codex"}, GitHubConfigID: fixtureGitHubConfigID, CatalogProfileID: fixtureCatalogProfileID, IdempotencyKey: "rejected", RequestHash: "request"}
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
