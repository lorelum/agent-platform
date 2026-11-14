package httpapi

import (
	"context"
	"crypto/rand"
	"errors"
	"testing"

	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/adapters/kubernetes/k8stest"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"github.com/lorelum/agent-platform/internal/assembly/mcp"
)

type cleanupGitHubSecrets struct {
	connections.Secrets
	calls int
}

func (s *cleanupGitHubSecrets) DeleteGitHubToken(ctx context.Context, id string) error {
	s.calls++
	if s.calls == 1 {
		return errors.New("injected Secret delete failure")
	}
	return s.Secrets.DeleteGitHubToken(ctx, id)
}

type cleanupLarkSecrets struct {
	connections.LarkSecrets
	calls int
}

func (s *cleanupLarkSecrets) DeleteLarkSecret(ctx context.Context, id string) error {
	s.calls++
	if s.calls == 1 {
		return errors.New("injected Secret delete failure")
	}
	return s.LarkSecrets.DeleteLarkSecret(ctx, id)
}

type cleanupMCPSecrets struct {
	mcp.Secrets
	calls int
}

func (s *cleanupMCPSecrets) DeleteMCPSecret(ctx context.Context, id string, worker bool) error {
	s.calls++
	if s.calls == 1 {
		return errors.New("injected Secret delete failure")
	}
	return s.Secrets.DeleteMCPSecret(ctx, id, worker)
}

func TestConnectionCleanupRetriesRetainOwnerAuthorization(t *testing.T) {
	for _, kind := range []string{"github", "lark", "mcp"} {
		t.Run(kind, func(t *testing.T) {
			s := newTestServer(t, "test-token")
			store := fixtureStore(s)
			base := context.Background()
			admin, err := s.accounts.Administrator(base)
			if err != nil {
				t.Fatal(err)
			}
			issued, err := s.accounts.Create(base, admin.ID, "other")
			if err != nil {
				t.Fatal(err)
			}
			password := rand.Text()
			if err := s.accounts.ChangePassword(base, issued.User.ID, issued.TemporaryPassword, password); err != nil {
				t.Fatal(err)
			}
			ownerCookie := loginSession(t, s.Handler(), "")
			otherCookie := loginNamed(t, s, "other", password)
			ctx := accounts.WithAccess(base, accounts.Access{ActorID: admin.ID, OwnerID: admin.ID})
			other := accounts.WithAccess(base, accounts.Access{ActorID: issued.User.ID, OwnerID: issued.User.ID})
			id := "github-000000000001"
			var path, table string
			var calls *int
			var remove func(context.Context) error
			var absent func() error
			var recreate func() error
			var present func() bool
			fixture := k8stest.NewGitHubFixture(t)
			switch kind {
			case "github":
				value := connections.GitHubConfig{ID: id, Name: "fixture"}
				if err := store.CreateGitHubConfig(ctx, value); err != nil {
					t.Fatal(err)
				}
				secret := &cleanupGitHubSecrets{Secrets: fixture.Secrets}
				service := connections.New(store, secret, nil)
				s.SetGitHubConfigService(service)
				path, table, calls = "/v1/github-configs/"+id, "github_configs", &secret.calls
				remove = func(c context.Context) error { return service.Delete(c, id) }
				absent = func() error { _, err := store.GetGitHubConfig(ctx, id); return err }
				if err := fixture.Secrets.WriteGitHubToken(ctx, id, []byte("synthetic-cleanup-token")); err != nil {
					t.Fatal(err)
				}
				present = func() bool { b, err := fixture.Secrets.ReadGitHubToken(ctx, id); return err == nil && len(b) != 0 }
				recreate = func() error { return store.CreateGitHubConfig(ctx, value) }
			case "lark":
				id = "lark-000000000001"
				value := connections.LarkConfig{ID: id, Name: "fixture", AppID: "cli_fixture", Brand: "feishu"}
				if err := store.SaveLarkConfig(ctx, value); err != nil {
					t.Fatal(err)
				}
				secret := &cleanupLarkSecrets{LarkSecrets: fixture.LarkSecrets}
				service := connections.NewLark(store, secret, nil)
				s.SetLarkService(service)
				path, table, calls = "/v1/lark-configs/"+id, "lark_configs", &secret.calls
				remove = func(c context.Context) error { return service.Delete(c, id) }
				absent = func() error { _, err := store.GetLarkConfig(ctx, id); return err }
				recreate = func() error { return store.SaveLarkConfig(ctx, value) }
				if err := fixture.LarkSecrets.WriteLarkSecret(ctx, id, []byte("synthetic-cleanup-token")); err != nil {
					t.Fatal(err)
				}
				present = func() bool { ok, err := fixture.LarkSecrets.HasLarkSecret(ctx, id); return err == nil && ok }
			case "mcp":
				id = "mcp-000000000000000000000001"
				value := mcp.Source{ID: id, Name: "fixture", Enabled: true, Transport: "stdio", Command: "tool"}
				if _, err := store.SaveMCPSource(ctx, value); err != nil {
					t.Fatal(err)
				}
				secret := &cleanupMCPSecrets{Secrets: k8stest.NewMCPSecrets(t)}
				service := mcp.New(store, secret, nil, nil)
				s.SetMCPService(service)
				path, table, calls = "/v1/mcp-sources/"+id+"?revision=1", "mcp_sources", &secret.calls
				remove = func(c context.Context) error { return service.Delete(c, id, 1) }
				absent = func() error { _, err := store.GetMCPSource(ctx, id); return err }
				recreate = func() error { _, err := store.SaveMCPSource(ctx, value); return err }
				content := []byte("synthetic-cleanup-secret")
				if err := secret.WriteMCPSecret(ctx, id, false, content, nil); err != nil {
					t.Fatal(err)
				}
				present = func() bool {
					b, err := secret.ReadMCPSecret(ctx, id, false, mcp.Digest(content))
					return err == nil && len(b) != 0
				}
			}
			if rec := serveSession(s, "DELETE", path, ownerCookie, "http://console.example"); rec.Code != 500 || *calls != 1 {
				t.Fatalf("first cleanup: status=%d calls=%d", rec.Code, *calls)
			}
			if !present() {
				t.Fatal("failed cleanup did not leave the Secret for retry")
			}
			if err := absent(); !errors.Is(err, apperr.ErrNotFound) {
				t.Fatalf("deleting source remains assemblable: %v", err)
			}
			if owner, err := store.ResourceOwner(ctx, table, id); err != nil || owner != admin.ID {
				t.Fatalf("cleanup ownership lost: owner=%q err=%v", owner, err)
			}
			if rec := serveSession(s, "DELETE", path, otherCookie, "http://console.example"); rec.Code != 404 || *calls != 1 {
				t.Fatalf("foreign HTTP cleanup: status=%d calls=%d", rec.Code, *calls)
			}
			if err := remove(other); !errors.Is(err, accounts.ErrForbidden) || *calls != 1 {
				t.Fatalf("foreign direct cleanup: err=%v calls=%d", err, *calls)
			}
			if rec := serveSession(s, "DELETE", path, ownerCookie, "http://console.example"); rec.Code != 204 || *calls != 2 {
				t.Fatalf("owner HTTP retry: status=%d calls=%d body=%s", rec.Code, *calls, rec.Body.String())
			}
			if present() {
				t.Fatal("successful retry did not remove the orphan Secret")
			}
			if err := remove(ctx); err != nil || *calls != 3 {
				t.Fatalf("owner direct retry: err=%v calls=%d", err, *calls)
			}
			if err := recreate(); err == nil {
				t.Fatal("deleted ID reused despite outstanding cleanup authorization")
			}
		})
	}
}
