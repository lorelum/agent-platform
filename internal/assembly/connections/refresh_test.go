package connections_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	githubadapter "github.com/lorelum/agent-platform/internal/adapters/github"
	storage "github.com/lorelum/agent-platform/internal/adapters/sqlite"
	. "github.com/lorelum/agent-platform/internal/assembly/connections"
)

func TestPATAccountRenamePersists(t *testing.T) {
	for _, operation := range []string{"check", "rotate"} {
		t.Run(operation, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "github.db")
			store, err := storage.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			var renamed atomic.Bool
			fixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				login := "old-login"
				if renamed.Load() {
					login = "renamed-login"
				}
				_, _ = fmt.Fprintf(w, `{"id":123,"login":%q}`, login)
			}))
			defer fixture.Close()
			checker := githubadapter.NewAccountChecker()
			service := New(store, &memorySecrets{values: map[string][]byte{}}, checker)
			checker.Client.Transport = localTransport{fixture.URL, fixture.Client().Transport}
			created, err := service.Create(ctx, "rename", "synthetic-first")
			if err != nil {
				t.Fatal(err)
			}
			renamed.Store(true)
			var result View
			if operation == "check" {
				result, err = service.Check(ctx, created.ID)
			} else {
				result, err = service.Rotate(ctx, created.ID, "synthetic-next")
			}
			if err != nil {
				t.Fatal(err)
			}
			if result.Login != "renamed-login" || result.AccountID != 123 {
				t.Fatalf("stale account response: %+v", result.GitHubConfig)
			}
			items, err := service.List(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(items) != 1 || items[0].Login != result.Login {
				t.Fatalf("list differs from account check: %+v", items)
			}
			if err = store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := storage.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			saved, err := reopened.GetGitHubConfig(ctx, created.ID)
			if err != nil {
				t.Fatal(err)
			}
			if saved.Login != "renamed-login" || saved.AccountID != 123 {
				t.Fatalf("account refresh was not persisted: %+v", saved)
			}
		})
	}
}

type readFaultSecrets struct {
	memorySecrets
	denyReads atomic.Bool
}

func (s *readFaultSecrets) ReadGitHubPAT(ctx context.Context, id string) ([]byte, error) {
	if s.denyReads.Load() {
		return nil, errors.New("synthetic read outage")
	}
	return s.memorySecrets.ReadGitHubPAT(ctx, id)
}

func TestPATVerifiedOperationSurvivesReadOutage(t *testing.T) {
	for _, operation := range []string{"check", "rotate"} {
		t.Run(operation, func(t *testing.T) {
			ctx := context.Background()
			store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "github.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			secrets := &readFaultSecrets{memorySecrets: memorySecrets{values: map[string][]byte{}}}
			var inject atomic.Bool
			fixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if inject.Load() {
					secrets.denyReads.Store(true)
				}
				_, _ = w.Write([]byte(`{"id":123,"login":"fixture"}`))
			}))
			defer fixture.Close()
			checker := githubadapter.NewAccountChecker()
			service := New(store, secrets, checker)
			checker.Client.Transport = localTransport{fixture.URL, fixture.Client().Transport}
			created, err := service.Create(ctx, "outage", "synthetic-first")
			if err != nil {
				t.Fatal(err)
			}
			inject.Store(true)
			var result View
			if operation == "check" {
				result, err = service.Check(ctx, created.ID)
			} else {
				result, err = service.Rotate(ctx, created.ID, "synthetic-next")
			}
			if err != nil {
				t.Fatalf("verified operation lost its result to a later read: %v", err)
			}
			if !result.CredentialAvailable || result.AccountID != 123 {
				t.Fatalf("verified account unavailable: %+v", result)
			}
			if operation == "rotate" && string(secrets.values[created.ID]) != "synthetic-next" {
				t.Fatal("replacement PAT was not saved")
			}
			if _, err = service.List(ctx); err == nil {
				t.Fatal("ordinary listing concealed the read outage")
			}
		})
	}
}
