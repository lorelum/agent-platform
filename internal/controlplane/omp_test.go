package controlplane_test

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	"strings"
	"sync"
	"testing"
	"time"

	ompconfig "github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	workerimage "github.com/lorelum/agent-platform/internal/image"
	"github.com/lorelum/agent-platform/internal/native/omp"
)

type residentOMPSecrets struct {
	mu        sync.Mutex
	profiles  map[string]map[string]string
	instance  map[string][]byte
	deleteErr error
}

func newResidentOMPSecrets() *residentOMPSecrets {
	return &residentOMPSecrets{profiles: map[string]map[string]string{}, instance: map[string][]byte{}}
}

func (f *residentOMPSecrets) GetProfileSecrets(_ context.Context, id string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]string{}
	for k, v := range f.profiles[id] {
		out[k] = v
	}
	return out, nil
}

func (f *residentOMPSecrets) PutProfileSecrets(_ context.Context, id string, values map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(values) == 0 {
		delete(f.profiles, id)
		return nil
	}
	out := map[string]string{}
	for k, v := range values {
		out[k] = v
	}
	f.profiles[id] = out
	return nil
}

func (f *residentOMPSecrets) DeleteProfileSecrets(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.profiles, id)
	return nil
}

func (f *residentOMPSecrets) EnsureInstanceModels(_ context.Context, id string, data []byte) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if current, ok := f.instance[id]; ok {
		if string(current) != string(data) {
			return false, omp.ErrSecretConflict
		}
		return false, nil
	}
	f.instance[id] = append([]byte(nil), data...)
	return true, nil
}

func (f *residentOMPSecrets) WriteInstanceModels(_ context.Context, id string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.instance[id] = append([]byte(nil), data...)
	return nil
}

func (f *residentOMPSecrets) ReadInstanceModels(_ context.Context, id string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.instance[id]
	if !ok {
		return nil, omp.ErrSecretMissing
	}
	return append([]byte(nil), data...), nil
}

func (f *residentOMPSecrets) DeleteInstanceModels(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return f.deleteErr
	}
	delete(f.instance, id)
	return nil
}

type completeOMPOperator struct{ *fakeOperator }

func completeResidentRefs(spec environment.WorkerSpec, refs environment.ObjectRefs) environment.ObjectRefs {
	claims := map[string]string{"workspace": spec.ContainerID + "-workspace", "paseo-home": spec.ContainerID + "-paseo"}
	names := []string{claims["workspace"]}
	if _, ok := spec.AgentImages["codex"]; ok {
		claims["codex-home"] = spec.ContainerID + "-codex"
		names = append(names, claims["codex-home"])
	}
	names = append(names, claims["paseo-home"])
	if _, ok := spec.AgentImages[omp.Framework]; ok {
		claims["omp-state"] = spec.ContainerID + "-omp-state"
		names = append(names, claims["omp-state"])
	}
	refs.VolumeClaims = claims
	refs.PVCs = names
	refs.IdentitySecret = environment.PaseoIdentitySecretName(spec.ContainerID)
	return refs
}

func (o *completeOMPOperator) Provision(ctx context.Context, spec environment.WorkerSpec) (environment.ObjectRefs, error) {
	refs, err := o.fakeOperator.Provision(ctx, spec)
	return completeResidentRefs(spec, refs), err
}

func (o *completeOMPOperator) Resume(ctx context.Context, spec environment.WorkerSpec, refs environment.ObjectRefs) (environment.ObjectRefs, error) {
	out, err := o.fakeOperator.Resume(ctx, spec, refs)
	return completeResidentRefs(spec, out), err
}

func (o *completeOMPOperator) Adopt(ctx context.Context, spec environment.WorkerSpec) (environment.ObjectRefs, error) {
	out, err := o.fakeOperator.Adopt(ctx, spec)
	return completeResidentRefs(spec, out), err
}

func (o *completeOMPOperator) Reconcile(ctx context.Context, spec environment.WorkerSpec) (environment.ReconcileResult, error) {
	refs, err := o.Provision(ctx, spec)
	return environment.ReconcileResult{Refs: refs, Changed: true}, err
}

type fakeOMPReloader struct {
	mu         sync.Mutex
	calls      int
	lastConfig string
	lastModels string
	err        error
}

func (f *fakeOMPReloader) ReloadConfig(_ context.Context, _ string, configSHA, modelsSHA string) (*omp.Activation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastConfig, f.lastModels = configSHA, modelsSHA
	if f.err != nil {
		return nil, f.err
	}
	return &omp.Activation{
		ConfigSHA256: configSHA, ModelsSHA256: modelsSHA,
		File:        omp.StageOutcome{Status: "succeeded"},
		Discovery:   omp.StageOutcome{Status: "succeeded"},
		Directories: []omp.DirectoryOutcome{},
		Sessions:    []omp.SessionOutcome{},
	}, nil
}

func ompResidentCandidate() environment.ResidentCombination {
	return environment.ResidentCombination{
		Base:        environment.ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: "baseline-v2.15"},
		GHVersion:   "2.97.0",
		LarkVersion: "1.0.99",
		Agents: map[string]environment.ResidentImage{
			"codex": {Repository: "ghcr.io/example/codex-assets", Tag: "baseline-v2.15"},
			"omp":   {Repository: "ghcr.io/example/omp-assets", Tag: "baseline-v2.15"},
		},
	}
}

const residentModelsYAML = `providers:
  main:
    baseUrl: https://api.example.test/v1
    apiKey: synthetic-resident-credential
`

func TestCreateOMPReportsCleanupFailureWithoutDeletingAcceptedState(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	if err := store.SetResidentCandidate(ctx, ompResidentCandidate()); err != nil {
		t.Fatal(err)
	}
	secrets := newResidentOMPSecrets()
	service := ompconfig.New(store, secrets)
	profile, err := service.Create(ctx, ompconfig.WriteRequest{Name: "cleanup", ConfigYAML: "{}\n", ModelsYAML: residentModelsYAML})
	if err != nil {
		t.Fatal(err)
	}
	creator, lifecycle, _ := newLifecycleServicesWithConfig(store, &completeOMPOperator{fakeOperator: &fakeOperator{}}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil, service, nil, nil)
	creator.SetOMPConfigService(service)
	request := controlplane.CreateRequest{Name: "duplicate-name", OMPConfigID: profile.ID, GitHubConfigID: fixtureGitHubConfigID, LarkConfigID: fixtureLarkConfigID, CatalogProfileID: fixtureCatalogProfileID}
	accepted, _, err := creator.Submit(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, store, accepted.ID, "running")
	// Running is recorded before the provision audit; isolate the duplicate-name
	// assertion from that background writer using the existing operation lock.
	unlock := lifecycle.Lock(accepted.ID)
	unlock()
	cleanupErr := errors.New("synthetic Secret deletion failure")
	secrets.mu.Lock()
	secrets.deleteErr = cleanupErr
	secrets.mu.Unlock()
	if _, _, err := creator.Submit(ctx, request); !errors.Is(err, cleanupErr) || !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("lost acceptance or cleanup failure: %v", err)
	}
	if _, err := store.GetContainer(ctx, accepted.ID); err != nil {
		t.Fatalf("accepted container changed: %v", err)
	}
	secrets.mu.Lock()
	defer secrets.mu.Unlock()
	if len(secrets.instance) != 2 || len(secrets.instance[accepted.ID]) == 0 {
		t.Fatalf("expected accepted Secret plus observable cleanup residue, got %d", len(secrets.instance))
	}
}

func TestCreateOMPWritesAcceptedSecretBeforeProvisionAndReplayNeverRewrites(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	if err := store.SetResidentCandidate(ctx, ompResidentCandidate()); err != nil {
		t.Fatal(err)
	}
	secrets := newResidentOMPSecrets()
	service := ompconfig.New(store, secrets)
	profile, err := service.Create(ctx, ompconfig.WriteRequest{Name: "dev", ConfigYAML: "extendedContext: true\n", ModelsYAML: residentModelsYAML})
	if err != nil {
		t.Fatal(err)
	}
	operator := &completeOMPOperator{fakeOperator: &fakeOperator{}}
	creator, _, _ := newLifecycleServicesWithConfig(store, operator, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil, service, nil, nil)
	request := controlplane.CreateRequest{
		Name: "omp-worker", Framework: "codex", Agents: []string{"codex", "omp"},
		OMPConfigID: profile.ID, IdempotencyKey: "create-omp", RequestHash: "request-hash",
		GitHubConfigID: fixtureGitHubConfigID, LarkConfigID: fixtureLarkConfigID, CatalogProfileID: fixtureCatalogProfileID,
	}
	if _, _, err := creator.Submit(ctx, request); !errors.Is(err, ompconfig.ErrSecretsUnavailable) {
		t.Fatalf("missing OMP service admitted: %v", err)
	}
	creator.SetOMPConfigService(service)
	created, replay, err := creator.Submit(ctx, request)
	if err != nil || replay {
		t.Fatalf("create=%+v replay=%v err=%v", created, replay, err)
	}
	waitForStatus(t, store, created.ID, "running")
	exact, err := service.ReadInstanceModels(ctx, created.ID)
	if err != nil || !strings.Contains(string(exact), "synthetic-resident-credential") {
		t.Fatalf("instance secret=%q err=%v", exact, err)
	}
	applied, found, err := store.GetAppliedOMPConfig(ctx, created.ID)
	if err != nil || !found || applied.ConfigID != profile.ID || applied.Version != 1 {
		t.Fatalf("applied=%+v found=%v err=%v", applied, found, err)
	}
	if strings.Contains(applied.ModelsYAML, "synthetic-resident-credential") || applied.ModelsSHA256 != ompconfig.HashOMPContent(exact) {
		t.Fatalf("DB snapshot hash/redaction wrong: %+v", applied)
	}
	operator.mu.Lock()
	spec := operator.lastSpec
	operator.mu.Unlock()
	if spec == nil || spec.OMP == nil || spec.OMP.ModelsSHA256 != applied.ModelsSHA256 || len(spec.AgentImages) != 2 {
		t.Fatalf("provision spec=%+v", spec)
	}
	before := string(exact)
	if _, err := service.Update(ctx, profile.ID, ompconfig.WriteRequest{Name: "dev", ConfigYAML: "extendedContext: false\n", ModelsYAML: residentModelsYAML}); err != nil {
		t.Fatal(err)
	}
	replayed, replay, err := creator.Submit(ctx, request)
	if err != nil || !replay || replayed.ID != created.ID {
		t.Fatalf("replay=%+v %v %v", replayed, replay, err)
	}
	after, err := service.ReadInstanceModels(ctx, created.ID)
	if err != nil || string(after) != before {
		t.Fatalf("replay mutated accepted secret: %q err=%v", after, err)
	}
	still, _, _ := store.GetAppliedOMPConfig(ctx, created.ID)
	if still.Version != 1 {
		t.Fatalf("replay repinned template: %+v", still)
	}
}

func TestRuntimeUpdateAdoptsOMPOnlyByExplicitSnapshotAndPreservesSet(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	if err := store.SetResidentCandidate(ctx, ompResidentCandidate()); err != nil {
		t.Fatal(err)
	}
	service := ompconfig.New(store, newResidentOMPSecrets())
	first, err := service.Create(ctx, ompconfig.WriteRequest{Name: "one", ConfigYAML: "a: 1\n", ModelsYAML: residentModelsYAML})
	if err != nil {
		t.Fatal(err)
	}
	secondModels := strings.Replace(residentModelsYAML, "synthetic-resident-credential", "synthetic-second-credential", 1)
	second, err := service.Create(ctx, ompconfig.WriteRequest{Name: "two", ConfigYAML: "b: 2\n", ModelsYAML: secondModels})
	if err != nil {
		t.Fatal(err)
	}
	creator, _, _ := newLifecycleServicesWithConfig(store, &completeOMPOperator{fakeOperator: &fakeOperator{}}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil, service, nil, nil)
	creator.SetOMPConfigService(service)
	creator.SetResidentReleaseSource(func(ctx context.Context) (environment.ResidentRelease, error) {
		combination, err := store.GetResidentCandidate(ctx)
		return environment.ResidentRelease{Combination: combination}, err
	})
	bothTarget := ompResidentCandidate()
	codexTarget, err := bothTarget.ForAgents([]string{"codex"})
	if err != nil {
		t.Fatal(err)
	}
	ompTarget, err := bothTarget.ForAgents([]string{"omp"})
	if err != nil {
		t.Fatal(err)
	}
	codexOnly, _, err := creator.Submit(ctx, controlplane.CreateRequest{Name: "codex-update", Framework: "codex", Agents: []string{"codex"}, GitHubConfigID: fixtureGitHubConfigID, LarkConfigID: fixtureLarkConfigID, CatalogProfileID: fixtureCatalogProfileID})
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, store, codexOnly.ID, "running")
	checked, err := creator.CheckResidentUpdate(ctx, codexOnly.ID)
	if err != nil || checked.Status != "no_update" || len(checked.Target.Agents) != 1 || checked.Target.Agents["omp"].Repository != "" {
		t.Fatal("complete publication's extra OMP asset created an update", checked, err)
	}
	later := bothTarget
	later.Base.Tag = "baseline-v2.16"
	creator.SetResidentReleaseSource(func(context.Context) (environment.ResidentRelease, error) {
		return environment.ResidentRelease{Combination: later}, nil
	})
	if _, _, err := creator.UpdateCombination(ctx, codexOnly.ID, "stale-confirmation", 0, false, "", codexTarget); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("changed publication silently replaced confirmed target", err)
	}
	creator.SetResidentReleaseSource(func(ctx context.Context) (environment.ResidentRelease, error) {
		combination, err := store.GetResidentCandidate(ctx)
		return environment.ResidentRelease{Combination: combination}, err
	})
	// No ompConfigId: retain the current Codex-only set and add nothing.
	kept, _, err := creator.UpdateCombination(ctx, codexOnly.ID, "keep-codex", 0, false, "", codexTarget)
	if err != nil {
		t.Fatalf("codex-only update: %v", err)
	}
	var refs environment.K8sRefs
	if err := json.Unmarshal([]byte(kept.K8sRefsJSON), &refs); err != nil || len(refs.Combination.Agents) != 1 || refs.Combination.Agents["omp"].Repository != "" || refs.VolumeClaims["omp-state"] != "" {
		t.Fatalf("implicit OMP install: %+v err=%v", refs, err)
	}
	// Explicit ompConfigId is the only adoption path: Codex-only becomes codex+omp.
	adopted, replay, err := creator.UpdateCombination(ctx, codexOnly.ID, "adopt-omp", 1, false, first.ID, bothTarget)
	if err != nil || replay || adopted.DesiredRevision != 2 {
		t.Fatalf("adopt=%+v replay=%v err=%v", adopted, replay, err)
	}
	refs = environment.K8sRefs{}
	if err := json.Unmarshal([]byte(adopted.K8sRefsJSON), &refs); err != nil || len(refs.Combination.Agents) != 2 || refs.VolumeClaims["omp-state"] != codexOnly.ID+"-omp-state" {
		t.Fatalf("adopted target=%+v err=%v", refs, err)
	}
	if exact, err := service.ReadInstanceModels(ctx, codexOnly.ID); err != nil || !strings.Contains(string(exact), "synthetic-resident-credential") {
		t.Fatalf("adopted secret=%q err=%v", exact, err)
	}
	// Already OMP: omitting ompConfigId keeps the exact snapshot and set.
	kept, _, err = creator.UpdateCombination(ctx, codexOnly.ID, "keep-omp", 2, false, "", bothTarget)
	if err != nil {
		t.Fatalf("keep snapshot: %v", err)
	}
	if applied, _, _ := store.GetAppliedOMPConfig(ctx, codexOnly.ID); applied.ConfigID != first.ID {
		t.Fatalf("snapshot changed without an explicit config: %+v", applied)
	}
	// Supplying another id replaces only content; the saved set stays codex+omp.
	updated, _, err := creator.UpdateCombination(ctx, codexOnly.ID, "replace-omp", 3, false, second.ID, bothTarget)
	if err != nil || updated.DesiredRevision != 4 {
		t.Fatalf("replace=%+v err=%v", updated, err)
	}
	if applied, _, _ := store.GetAppliedOMPConfig(ctx, codexOnly.ID); applied.ConfigID != second.ID || !strings.Contains(applied.ModelsYAML, omp.RedactionSentinel) {
		t.Fatalf("applied=%+v", applied)
	}
	if exact, err := service.ReadInstanceModels(ctx, codexOnly.ID); err != nil || !strings.Contains(string(exact), "synthetic-second-credential") {
		t.Fatalf("secret=%q err=%v", exact, err)
	}
	// Replaying an older accepted update must not overwrite a newer instance
	// Secret or resolve the profile's latest credential values.
	if _, replay, err := creator.UpdateCombination(ctx, codexOnly.ID, "adopt-omp", 1, false, first.ID, bothTarget); err != nil || !replay {
		t.Fatalf("old update replay: replay=%v err=%v", replay, err)
	}
	if exact, err := service.ReadInstanceModels(ctx, codexOnly.ID); err != nil || !strings.Contains(string(exact), "synthetic-second-credential") {
		t.Fatalf("old replay replaced newer accepted credentials: %q err=%v", exact, err)
	}
	for _, request := range []struct {
		key      string
		revision int64
		configID string
	}{
		{"adopt-omp", 1, second.ID}, // A -> B
		{"keep-codex", 0, first.ID}, // empty -> A
		{"adopt-omp", 1, ""},        // A -> empty
	} {
		if _, _, err := creator.UpdateCombination(ctx, codexOnly.ID, request.key, request.revision, false, request.configID, bothTarget); !errors.Is(err, apperr.ErrConflict) {
			t.Fatalf("changed config selection reused key %s: %v", request.key, err)
		}
	}
	if _, err := service.Update(ctx, first.ID, ompconfig.WriteRequest{Name: "one", ConfigYAML: "changed: true\n", ModelsYAML: secondModels}); err != nil {
		t.Fatal(err)
	}
	replayed, replay, err := creator.UpdateCombination(ctx, codexOnly.ID, "adopt-omp", 1, false, " "+first.ID+"\t", bothTarget)
	if err != nil || !replay || replayed.K8sRefsJSON != adopted.K8sRefsJSON || replayed.DesiredRevision != adopted.DesiredRevision {
		t.Fatalf("normalized replay lost accepted target: replay=%v err=%v", replay, err)
	}
	if exact, err := service.ReadInstanceModels(ctx, codexOnly.ID); err != nil || !strings.Contains(string(exact), "synthetic-second-credential") {
		t.Fatal("replay rewrote newer instance Secret")
	}
	// OMP-only creations keep their exact set; Codex is never implicitly added.
	ompOnly, _, err := creator.Submit(ctx, controlplane.CreateRequest{Name: "omp-only", Framework: "omp", Agents: []string{"omp"}, OMPConfigID: first.ID, GitHubConfigID: fixtureGitHubConfigID, LarkConfigID: fixtureLarkConfigID})
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, store, ompOnly.ID, "running")
	kept, _, err = creator.UpdateCombination(ctx, ompOnly.ID, "keep-omp-only", 0, false, "", ompTarget)
	if err != nil {
		t.Fatalf("omp-only update: %v", err)
	}
	refs = environment.K8sRefs{}
	if err := json.Unmarshal([]byte(kept.K8sRefsJSON), &refs); err != nil || len(refs.Combination.Agents) != 1 || refs.Combination.Agents["omp"].Repository == "" || refs.Combination.Agents["codex"].Repository != "" || refs.VolumeClaims["codex-home"] != "" || refs.VolumeClaims["omp-state"] != ompOnly.ID+"-omp-state" {
		t.Fatalf("omp-only target changed: %+v err=%v", refs, err)
	}
	// A later candidate missing a selected asset rejects the update.
	candidate := ompResidentCandidate()
	candidate.Agents = map[string]environment.ResidentImage{"omp": candidate.Agents["omp"]}
	if err := store.SetResidentCandidate(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	if _, _, err := creator.UpdateCombination(ctx, codexOnly.ID, "missing-asset", 4, false, second.ID, bothTarget); !errors.Is(err, workerimage.ErrFrameworkImageUnavailable) {
		t.Fatalf("missing selected asset admitted: %v", err)
	}
	// Keeping an accepted snapshot fails closed when its Secret is gone/tampered.
	if err := store.SetResidentCandidate(ctx, ompResidentCandidate()); err != nil {
		t.Fatal(err)
	}
	if err := service.DeleteInstanceModels(ctx, codexOnly.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := creator.UpdateCombination(ctx, codexOnly.ID, "keep-missing", 4, false, "", bothTarget); !errors.Is(err, omp.ErrSecretMissing) {
		t.Fatalf("missing secret accepted: %v", err)
	}
	if current, _ := store.GetContainer(ctx, codexOnly.ID); current.DesiredRevision != 4 {
		t.Fatalf("failed update advanced revision: %d", current.DesiredRevision)
	}
	if err := service.WriteInstanceModels(ctx, codexOnly.ID, []byte("providers:\n  main:\n    apiKey: tampered\n")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := creator.UpdateCombination(ctx, codexOnly.ID, "keep-tampered", 4, false, "", bothTarget); !errors.Is(err, omp.ErrSecretConflict) {
		t.Fatalf("tampered secret accepted: %v", err)
	}
	if err := service.WriteInstanceModels(ctx, codexOnly.ID, []byte(strings.Replace(residentModelsYAML, "synthetic-resident-credential", "synthetic-second-credential", 1))); err != nil {
		t.Fatal(err)
	}
	if _, _, err := creator.UpdateCombination(ctx, codexOnly.ID, "keep-exact", 4, false, "", bothTarget); err != nil {
		t.Fatalf("exact snapshot rejected: %v", err)
	}
}

func TestApplyOMPConfigRevealsStatusAndRejectsCodexOnly(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	if err := store.SetResidentCandidate(ctx, ompResidentCandidate()); err != nil {
		t.Fatal(err)
	}
	service := ompconfig.New(store, newResidentOMPSecrets())
	profile, err := service.Create(ctx, ompconfig.WriteRequest{Name: "dev", ConfigYAML: "a: 1\n", ModelsYAML: residentModelsYAML})
	if err != nil {
		t.Fatal(err)
	}
	operator := &completeOMPOperator{fakeOperator: &fakeOperator{}}
	reloader := &fakeOMPReloader{}
	creator, _, app := newLifecycleServicesWithConfig(store, operator, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil, service, nil, reloader)
	creator.SetOMPConfigService(service)
	// Create the Codex-only fixture before any asynchronous OMP apply chain starts,
	// so its storage transaction never races the background chain.
	codex, _, err := creator.Submit(ctx, controlplane.CreateRequest{Name: "codex-only", Framework: "codex", Agents: []string{"codex"}, GitHubConfigID: fixtureGitHubConfigID, LarkConfigID: fixtureLarkConfigID, CatalogProfileID: fixtureCatalogProfileID})
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, store, codex.ID, "running")
	if _, err := app.ApplyOMPConfig(ctx, codex.ID, "", "op-test"); !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("codex-only apply admitted: %v", err)
	}
	created, _, err := creator.Submit(ctx, controlplane.CreateRequest{Name: "omp-apply", Framework: "codex", Agents: []string{"codex", "omp"}, OMPConfigID: profile.ID, GitHubConfigID: fixtureGitHubConfigID, LarkConfigID: fixtureLarkConfigID, CatalogProfileID: fixtureCatalogProfileID})
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, store, created.ID, "running")
	accepted, err := app.ApplyOMPConfig(ctx, created.ID, "", "op-test")
	if err != nil || accepted.ConfigID != profile.ID {
		t.Fatalf("apply=%+v err=%v", accepted, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		activation, found, err := store.LatestOMPActivation(ctx, created.ID)
		if err == nil && found && activation.Action == "container.omp.activated" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	activation, found, err := store.LatestOMPActivation(ctx, created.ID)
	if err != nil || !found || activation.Action != "container.omp.activated" || !strings.Contains(activation.DetailJSON, "modelsSHA256") {
		t.Fatalf("activation=%+v found=%v err=%v", activation, found, err)
	}
	reloader.mu.Lock()
	calls := reloader.calls
	reloader.mu.Unlock()
	if calls == 0 {
		t.Fatal("native refresh not requested")
	}
	if exact, err := service.ReadInstanceModels(ctx, created.ID); err != nil || !strings.Contains(string(exact), "synthetic-resident-credential") {
		t.Fatalf("apply secret=%q err=%v", exact, err)
	}
	second, _ := service.Create(ctx, ompconfig.WriteRequest{Name: "two", ConfigYAML: "b: 2\n", ModelsYAML: strings.Replace(residentModelsYAML, "synthetic-resident-credential", "synthetic-new-credential", 1)})
	if _, err := app.ApplyOMPConfig(ctx, created.ID, second.ID, "op-update"); err != nil {
		t.Fatal(err)
	}
	if exact, err := service.ReadInstanceModels(ctx, created.ID); err != nil || !strings.Contains(string(exact), "synthetic-new-credential") {
		t.Fatalf("apply new config secret=%q err=%v", exact, err)
	}
}

func TestReapplyOMPUsesAcceptedSnapshotAndPreservesPodWhenReloadIsUnknown(t *testing.T) {
	for _, reloadFailure := range []bool{false, true} {
		name := "unavailable"
		if reloadFailure {
			name = "failed"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := openLifecycleStore(t)
			if err := store.SetResidentCandidate(ctx, ompResidentCandidate()); err != nil {
				t.Fatal(err)
			}
			service := ompconfig.New(store, newResidentOMPSecrets())
			profile, err := service.Create(ctx, ompconfig.WriteRequest{Name: "accepted", ConfigYAML: "a: 1\n", ModelsYAML: residentModelsYAML})
			if err != nil {
				t.Fatal(err)
			}
			var reloader *fakeOMPReloader
			var ompReloader ompconfig.OMPConfigReloader
			if reloadFailure {
				reloader = &fakeOMPReloader{err: errors.New("synthetic reload failure")}
				ompReloader = reloader
			}
			creator, _, app := newLifecycleServicesWithConfig(store, &completeOMPOperator{fakeOperator: &fakeOperator{}}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil, service, nil, ompReloader)
			creator.SetOMPConfigService(service)
			created, _, err := creator.Submit(ctx, controlplane.CreateRequest{Name: "omp-reapply", Framework: "omp", Agents: []string{"omp"}, OMPConfigID: profile.ID, GitHubConfigID: fixtureGitHubConfigID, LarkConfigID: fixtureLarkConfigID})
			if err != nil {
				t.Fatal(err)
			}
			waitForStatus(t, store, created.ID, "running")
			before := mustContainer(t, store, created.ID)
			fixed, found, err := store.GetAppliedOMPConfig(ctx, created.ID)
			if err != nil || !found {
				t.Fatalf("accepted snapshot found=%v err=%v", found, err)
			}
			exact, err := service.ReadInstanceModels(ctx, created.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := service.Update(ctx, profile.ID, ompconfig.WriteRequest{Name: "accepted", ConfigYAML: "changed: true\n", ModelsYAML: strings.Replace(residentModelsYAML, "synthetic-resident-credential", "synthetic-new-credential", 1)}); err != nil {
				t.Fatal(err)
			}
			accepted, err := app.ApplyOMPConfig(ctx, created.ID, "", "reapply-unknown")
			if err != nil || accepted.Version != fixed.Version || accepted.ConfigSHA256 != fixed.ConfigSHA256 || accepted.ModelsSHA256 != fixed.ModelsSHA256 {
				t.Fatalf("reapply changed fixed snapshot: %+v err=%v", accepted, err)
			}
			deadline := time.Now().Add(2 * time.Second)
			for {
				activation, found, err := store.LatestOMPActivation(ctx, created.ID)
				if err != nil {
					t.Fatal(err)
				}
				if found && activation.Action == "container.omp.failed" {
					var detail struct {
						Unknown     bool   `json:"unknown"`
						OperationID string `json:"operationId"`
					}
					if err := json.Unmarshal([]byte(activation.DetailJSON), &detail); err != nil || !detail.Unknown || detail.OperationID != "reapply-unknown" {
						t.Fatalf("missing unknown activation evidence: %s err=%v", activation.DetailJSON, err)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("unknown activation evidence not recorded")
				}
				time.Sleep(5 * time.Millisecond)
			}
			after := mustContainer(t, store, created.ID)
			if after.Status != "running" || after.K8sRefsJSON != before.K8sRefsJSON || after.DesiredRevision != before.DesiredRevision {
				t.Fatalf("unknown reload changed environment: before=%+v after=%+v", before, after)
			}
			if current, err := service.ReadInstanceModels(ctx, created.ID); err != nil || string(current) != string(exact) {
				t.Fatalf("reapply rewrote accepted Secret: %q err=%v", current, err)
			}
			if reloader != nil {
				reloader.mu.Lock()
				calls, configSHA, modelsSHA := reloader.calls, reloader.lastConfig, reloader.lastModels
				reloader.mu.Unlock()
				if calls != 1 || configSHA != fixed.ConfigSHA256 || modelsSHA != fixed.ModelsSHA256 {
					t.Fatalf("reload did not use exact accepted hashes: calls=%d config=%s models=%s", calls, configSHA, modelsSHA)
				}
			}
		})
	}
}
