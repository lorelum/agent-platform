package connections_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	githubadapter "github.com/lorelum/agent-platform/internal/adapters/github"
	storage "github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/apperr"
	. "github.com/lorelum/agent-platform/internal/assembly/connections"
)

// Domain fake models Secret contents/failures; client-go behavior is exercised
// separately in adapters/kubernetes with the official clientset.
type memorySecrets struct {
	values    map[string][]byte
	writeErr  error
	deleteErr error
}

func (m *memorySecrets) ReadGitHubPAT(_ context.Context, id string) ([]byte, error) {
	return m.values[id], nil
}
func (m *memorySecrets) WriteGitHubPAT(_ context.Context, id string, value []byte) error {
	if m.writeErr != nil {
		return m.writeErr
	}
	m.values[id] = append([]byte(nil), value...)
	return nil
}
func (m *memorySecrets) DeleteGitHubPAT(_ context.Context, id string) error {
	if m.deleteErr != nil {
		return m.deleteErr
	}
	delete(m.values, id)
	return nil
}

type localTransport struct {
	endpoint  string
	transport http.RoundTripper
}

func (l localTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	u := *r.URL
	clone.URL = &u
	clone.URL.Scheme = "https"
	clone.URL.Host = strings.TrimPrefix(l.endpoint, "https://")
	return l.transport.RoundTrip(clone)
}

func TestPATIdentityAndFailureConsistency(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "github.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	secrets := &memorySecrets{values: map[string][]byte{}}
	fixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer synthetic-first", "Bearer synthetic-second":
			_, _ = w.Write([]byte(`{"id":123,"login":"fixture-account"}`))
		case "Bearer synthetic-other":
			_, _ = w.Write([]byte(`{"id":456,"login":"other-account"}`))
		default:
			w.WriteHeader(401)
		}
	}))
	defer fixture.Close()
	checker := githubadapter.NewAccountChecker()
	service := New(store, secrets, checker)
	checker.Client.Transport = localTransport{fixture.URL, fixture.Client().Transport}
	profile, err := service.Create(ctx, "development", "synthetic-first")
	if err != nil {
		t.Fatal(err)
	}
	if profile.AccountID != 123 || profile.Login != "fixture-account" || !profile.CredentialAvailable {
		t.Fatalf("account metadata mismatch: %+v", profile)
	}
	if _, err = service.Rotate(ctx, profile.ID, "synthetic-other"); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("identity replacement admitted: %v", err)
	}
	if string(secrets.values[profile.ID]) != "synthetic-first" {
		t.Fatal("rejected identity changed PAT")
	}
	if _, err = service.Rotate(ctx, profile.ID, "synthetic-second"); err != nil {
		t.Fatal(err)
	}
	if string(secrets.values[profile.ID]) != "synthetic-second" || len(secrets.values) != 1 {
		t.Fatal("rotation did not update same Secret")
	}
	if _, err = service.Rotate(ctx, profile.ID, "synthetic-invalid"); !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("upstream authorization failure admitted: %v", err)
	}
	if string(secrets.values[profile.ID]) != "synthetic-second" {
		t.Fatal("rejected PAT replaced working credential")
	}
	secrets.writeErr = errors.New("fixture write denied")
	if _, err = service.Rotate(ctx, profile.ID, "synthetic-first"); err == nil {
		t.Fatal("failed Secret write reported success")
	}
	if string(secrets.values[profile.ID]) != "synthetic-second" {
		t.Fatal("failed write changed credential")
	}
	secrets.writeErr = nil
	if _, err = service.Create(ctx, "development", "synthetic-first"); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("duplicate metadata accepted: %v", err)
	}
	if len(secrets.values) != 1 {
		t.Fatal("DB failure left newly created credential")
	}
	delete(secrets.values, profile.ID)
	views, err := service.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(views) != 1 || views[0].CredentialAvailable {
		t.Fatal("missing Secret advertised available")
	}
	if _, err = service.Resolve(ctx, profile.ID); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("missing credential selected: %v", err)
	}
	encoded, err := json.Marshal(views)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "synthetic-") {
		t.Fatal("PAT leaked into ordinary view")
	}
	if _, err = service.Rotate(ctx, profile.ID, "synthetic-second"); err != nil {
		t.Fatal(err)
	}
	if _, err = service.Check(ctx, profile.ID); err != nil {
		t.Fatal(err)
	}
	secrets.deleteErr = errors.New("fixture deletion denied")
	if err = service.Delete(ctx, profile.ID); err == nil {
		t.Fatal("partial Secret deletion advertised success")
	}
	if _, err = store.GetGitHubConfig(ctx, profile.ID); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatal("failed deletion left selectable metadata")
	}
	secrets.deleteErr = nil
	if err = service.Delete(ctx, profile.ID); err != nil {
		t.Fatal(err)
	}
	if len(secrets.values) != 0 {
		t.Fatal("retry did not clean orphan Secret")
	}
}
