package ompconfig

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lorelum/agent-platform/internal/agents/omp"
	"github.com/lorelum/agent-platform/internal/storage"
)

type fakeSecrets struct {
	mu        sync.Mutex
	profiles  map[string]map[string]string
	instance  map[string][]byte
	putErrors []error
	deleteErr error
}

func newFakeSecrets() *fakeSecrets {
	return &fakeSecrets{profiles: map[string]map[string]string{}, instance: map[string][]byte{}}
}

func (f *fakeSecrets) GetProfileSecrets(_ context.Context, id string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	values := map[string]string{}
	for key, value := range f.profiles[id] {
		values[key] = value
	}
	return values, nil
}

func (f *fakeSecrets) PutProfileSecrets(_ context.Context, id string, values map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.putErrors) > 0 {
		err := f.putErrors[0]
		f.putErrors = f.putErrors[1:]
		if err != nil {
			return err
		}
	}
	if len(values) == 0 {
		if f.deleteErr != nil {
			return f.deleteErr
		}
		delete(f.profiles, id)
		return nil
	}
	copied := map[string]string{}
	for key, value := range values {
		copied[key] = value
	}
	f.profiles[id] = copied
	return nil
}

func (f *fakeSecrets) DeleteProfileSecrets(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return f.deleteErr
	}
	delete(f.profiles, id)
	return nil
}

func (f *fakeSecrets) EnsureInstanceModels(_ context.Context, id string, data []byte) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if existing, ok := f.instance[id]; ok {
		if !bytes.Equal(existing, data) {
			return false, omp.ErrSecretConflict
		}
		return false, nil
	}
	f.instance[id] = append([]byte(nil), data...)
	return true, nil
}

func (f *fakeSecrets) WriteInstanceModels(_ context.Context, id string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.instance[id] = append([]byte(nil), data...)
	return nil
}

func (f *fakeSecrets) ReadInstanceModels(_ context.Context, id string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.instance[id]
	if !ok {
		return nil, omp.ErrSecretMissing
	}
	return append([]byte(nil), data...), nil
}

func (f *fakeSecrets) DeleteInstanceModels(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.instance, id)
	return nil
}

const testModels = `providers:
  main:
    baseUrl: https://api.example.test/v1
    api: openai-completions
    apiKey: synthetic-live-credential
    headers:
      X-Org-Key: org-secret
`

func newService(t *testing.T) (*Service, *storage.Store, *fakeSecrets) {
	t.Helper()
	store, err := storage.Open(context.Background(), t.TempDir()+"/ompconfig.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	secrets := newFakeSecrets()
	return New(store, secrets), store, secrets
}

func TestCreateStoresMaskedTextAndRevealsOnlyOnDemand(t *testing.T) {
	service, store, secrets := newService(t)
	profile, err := service.Create(context.Background(), WriteRequest{Name: "dev", ConfigYAML: "extendedContext: true\n", ModelsYAML: testModels})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := store.GetOMPConfig(context.Background(), profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains([]byte(stored.ModelsYAML), []byte("synthetic-live-credential")) || !bytes.Contains([]byte(stored.ModelsYAML), []byte(omp.RedactionSentinel)) {
		t.Fatalf("ordinary storage leaked: %s", stored.ModelsYAML)
	}
	if len(secrets.profiles[profile.ID]) != 2 {
		t.Fatalf("secrets=%v", secrets.profiles[profile.ID])
	}
	masked, err := service.Get(context.Background(), profile.ID, false)
	if err != nil || bytes.Contains([]byte(masked.ModelsYAML), []byte("synthetic-live-credential")) {
		t.Fatalf("masked get leaked: %+v %v", masked, err)
	}
	revealed, err := service.Get(context.Background(), profile.ID, true)
	if err != nil || !bytes.Contains([]byte(revealed.ModelsYAML), []byte("synthetic-live-credential")) || !bytes.Contains([]byte(revealed.ModelsYAML), []byte("org-secret")) {
		t.Fatalf("include=%+v err=%v", revealed, err)
	}
	// Export uses the same reveal path and stays exact for the accepted bytes.
	snapshot, err := service.Resolve(context.Background(), profile.ID)
	if err != nil || !bytes.Contains(snapshot.RealModelsYAML, []byte("synthetic-live-credential")) {
		t.Fatalf("snapshot=%+v err=%v", snapshot, err)
	}
	if storage.HashOMPContent(snapshot.RealModelsYAML) != snapshot.ModelsSHA256 {
		t.Fatal("models hash is not the exact accepted plaintext hash")
	}
	if storage.HashOMPContent([]byte(snapshot.ModelsYAML)) == snapshot.ModelsSHA256 {
		t.Fatal("masked models must not be hashed as accepted content")
	}
}

func TestUpdateSentinelPreservesAndEmptyClears(t *testing.T) {
	service, store, secrets := newService(t)
	profile, err := service.Create(context.Background(), WriteRequest{Name: "dev", ConfigYAML: "a: 1\n", ModelsYAML: testModels})
	if err != nil {
		t.Fatal(err)
	}
	masked, err := service.Get(context.Background(), profile.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := service.Update(context.Background(), profile.ID, WriteRequest{Name: "dev", ConfigYAML: "a: 2\n", ModelsYAML: masked.ModelsYAML})
	if err != nil || updated.Version != 2 {
		t.Fatalf("update=%+v %v", updated, err)
	}
	if secrets.profiles[profile.ID]["providers.main.apiKey"] != "synthetic-live-credential" {
		t.Fatal("sentinel did not preserve stored credential")
	}
	cleared := `providers:
  main:
    baseUrl: https://api.example.test/v1
    api: openai-completions
    apiKey: ""
`
	if _, err := service.Update(context.Background(), profile.ID, WriteRequest{Name: "dev", ConfigYAML: "a: 2\n", ModelsYAML: cleared}); err != nil {
		t.Fatal(err)
	}
	if _, ok := secrets.profiles[profile.ID]["providers.main.apiKey"]; ok {
		t.Fatalf("cleared credential retained: %v", secrets.profiles[profile.ID])
	}
	stored, err := store.GetOMPConfig(context.Background(), profile.ID)
	if err != nil || bytes.Contains([]byte(stored.ModelsYAML), []byte(omp.RedactionSentinel)) {
		t.Fatalf("cleared profile still masked: %s %v", stored.ModelsYAML, err)
	}
}

func TestUnknownSentinelRejectedAndConfigCredentialsRejected(t *testing.T) {
	service, _, _ := newService(t)
	if _, err := service.Create(context.Background(), WriteRequest{Name: "x", ConfigYAML: "a: 1\n", ModelsYAML: "providers:\n  m:\n    apiKey: " + omp.RedactionSentinel + "\n"}); !errors.Is(err, omp.ErrUnknownSentinel) {
		t.Fatalf("unknown sentinel: %v", err)
	}
	if _, err := service.Create(context.Background(), WriteRequest{Name: "x", ConfigYAML: "apiKey: synthetic-invalid-credential\n", ModelsYAML: testModels}); !errors.Is(err, omp.ErrPlatformCredential) {
		t.Fatalf("config credentials: %v", err)
	}
}

func TestDeleteReferencedProfileConflictsAndPurgeKeepsSharedConfig(t *testing.T) {
	service, store, secrets := newService(t)
	ctx := context.Background()
	profile, err := service.Create(ctx, WriteRequest{Name: "dev", ConfigYAML: "a: 1\n", ModelsYAML: testModels})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetResidentCandidate(ctx, storage.ResidentCombination{
		Base: storage.ResidentImage{Repository: "ghcr.io/example/resident", Tag: "baseline-v2.15"},
		Agents: map[string]storage.ResidentImage{
			"codex": {Repository: "ghcr.io/example/codex", Tag: "baseline-v2.15"},
			"omp":   {Repository: "ghcr.io/example/omp", Tag: "baseline-v2.15"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := service.Resolve(ctx, profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	container := &storage.Container{
		ID: "ctr-apply", Name: "apply", Framework: "codex", Status: "creating", ConfigJSON: "{}",
		ResidentAgents: []string{"codex", "omp"},
		OMPConfig: &storage.AppliedOMPInput{
			ConfigID: snapshot.ConfigID, Version: snapshot.Version, ConfigYAML: snapshot.ConfigYAML,
			ModelsYAML: snapshot.ModelsYAML, ConfigSHA256: snapshot.ConfigSHA256, ModelsSHA256: snapshot.ModelsSHA256,
		},
	}
	if _, _, err := store.CreateContainerIdempotent(ctx, container, "create", "hash", 0); err != nil {
		t.Fatal(err)
	}
	if err := service.Delete(ctx, profile.ID); !errors.Is(err, ErrConfigInUse) {
		t.Fatalf("referenced delete: %v", err)
	}
	if secrets.profiles[profile.ID]["providers.main.apiKey"] != "synthetic-live-credential" {
		t.Fatal("referenced delete altered shared credentials")
	}
	if err := store.DeleteContainer(ctx, container.ID); err != nil {
		t.Fatal(err)
	}
	if err := service.Delete(ctx, profile.ID); err != nil {
		t.Fatalf("purged container should free the profile: %v", err)
	}
}

func TestNativeMappingServiceDiscovery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer synthetic-live-credential" || r.Header.Get("X-Org-Key") != "org-secret" {
			t.Error("native provider address or credential was not resolved")
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"native-model"}]}`))
	}))
	defer server.Close()
	service, _, _ := newService(t)
	models := strings.Replace(testModels, "https://api.example.test/v1", server.URL+"/v1", 1)
	if err := omp.ValidateModelsYAML(models); err != nil {
		t.Fatalf("native mapping rejected: %v", err)
	}
	profile, err := service.Create(context.Background(), WriteRequest{Name: "native", ConfigYAML: "extendedContext: true\n", ModelsYAML: models})
	if err != nil {
		t.Fatal(err)
	}
	provider, ids, err := service.DiscoverModels(context.Background(), profile.ID, "main")
	if err != nil || provider != "main" || len(ids) != 1 || ids[0] != "native-model" {
		t.Fatalf("native discovery provider=%s models=%v err=%v", provider, ids, err)
	}
}

func TestCreateDatabaseFailureRollsBackSecretsAndReportsCleanupFailure(t *testing.T) {
	for _, failCleanup := range []bool{false, true} {
		t.Run(fmt.Sprint(failCleanup), func(t *testing.T) {
			service, store, secrets := newService(t)
			ctx := context.Background()
			if _, err := service.Create(ctx, WriteRequest{ID: "taken", Name: "duplicate", ConfigYAML: "a: 1\n", ModelsYAML: testModels}); err != nil {
				t.Fatal(err)
			}
			cleanupErr := errors.New("injected credential cleanup failure")
			if failCleanup {
				secrets.deleteErr = cleanupErr
			}
			_, err := service.Create(ctx, WriteRequest{ID: "fresh", Name: "duplicate", ConfigYAML: "a: 1\n", ModelsYAML: testModels})
			if !errors.Is(err, storage.ErrConflict) || errors.Is(err, cleanupErr) != failCleanup {
				t.Fatalf("database/cleanup causes not preserved: %v", err)
			}
			if strings.Contains(err.Error(), "synthetic-live-credential") || strings.Contains(err.Error(), "org-secret") {
				t.Fatal("failure exposed credential values")
			}
			if _, err := store.GetOMPConfig(ctx, "fresh"); !errors.Is(err, storage.ErrNotFound) {
				t.Fatalf("failed create persisted profile: %v", err)
			}
			_, remains := secrets.profiles["fresh"]
			if remains != failCleanup {
				t.Fatalf("Secret cleanup state=%v, failure=%v", remains, failCleanup)
			}
			if failCleanup {
				secrets.deleteErr = nil
				if err := service.Delete(ctx, "fresh"); err != nil {
					t.Fatalf("could not clean up failed-create credentials: %v", err)
				}
				if _, ok := secrets.profiles["fresh"]; ok {
					t.Fatal("failed-create credential cleanup left an orphan")
				}
			}
		})
	}
}

func TestUpdateDatabaseFailureRestoresSecretsAndReportsRestoreFailure(t *testing.T) {
	for _, failRestore := range []bool{false, true} {
		t.Run(fmt.Sprint(failRestore), func(t *testing.T) {
			service, store, secrets := newService(t)
			ctx := context.Background()
			profile, err := service.Create(ctx, WriteRequest{ID: "original", Name: "original", ConfigYAML: "a: 1\n", ModelsYAML: testModels})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := service.Create(ctx, WriteRequest{ID: "taken", Name: "duplicate", ConfigYAML: "a: 1\n", ModelsYAML: testModels}); err != nil {
				t.Fatal(err)
			}
			restoreErr := errors.New("injected credential restore failure")
			if failRestore {
				secrets.putErrors = []error{nil, restoreErr}
			}
			changed := strings.Replace(testModels, "synthetic-live-credential", "synthetic-replacement", 1)
			_, err = service.Update(ctx, profile.ID, WriteRequest{Name: "duplicate", ConfigYAML: "a: 2\n", ModelsYAML: changed})
			if !errors.Is(err, storage.ErrConflict) || errors.Is(err, restoreErr) != failRestore {
				t.Fatalf("database/restore causes not preserved: %v", err)
			}
			if strings.Contains(err.Error(), "synthetic-live-credential") || strings.Contains(err.Error(), "synthetic-replacement") {
				t.Fatal("failure exposed credential values")
			}
			current, err := store.GetOMPConfig(ctx, profile.ID)
			if err != nil || current.Version != profile.Version || current.Name != profile.Name || current.ConfigYAML != profile.ConfigYAML {
				t.Fatalf("failed update changed accepted profile: %+v err=%v", current, err)
			}
			want := "synthetic-live-credential"
			if failRestore {
				want = "synthetic-replacement"
			}
			if secrets.profiles[profile.ID]["providers.main.apiKey"] != want {
				t.Fatal("Secret rollback did not match the actual failure outcome")
			}
		})
	}
}

func TestDeleteSecretFailureCanBeRetried(t *testing.T) {
	service, store, secrets := newService(t)
	ctx := context.Background()
	profile, err := service.Create(ctx, WriteRequest{Name: "delete", ConfigYAML: "a: 1\n", ModelsYAML: testModels})
	if err != nil {
		t.Fatal(err)
	}
	deleteErr := errors.New("injected credential delete failure")
	secrets.deleteErr = deleteErr
	if err := service.Delete(ctx, profile.ID); !errors.Is(err, deleteErr) {
		t.Fatalf("delete failure was not observable: %v", err)
	}
	if _, ok := secrets.profiles[profile.ID]; !ok {
		t.Fatal("failing Secret delete unexpectedly removed credentials")
	}
	secrets.deleteErr = nil
	if err := service.Delete(ctx, profile.ID); err != nil {
		t.Fatalf("retry could not finish Secret cleanup: %v", err)
	}
	if _, ok := secrets.profiles[profile.ID]; ok {
		t.Fatal("retry left orphaned credentials")
	}
	if _, err := store.GetOMPConfig(ctx, profile.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("deleted profile remains: %v", err)
	}
	if err := service.Delete(ctx, profile.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("entirely absent profile lost NotFound semantics: %v", err)
	}
}
