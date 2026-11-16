package k8s_test

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/lorelum/agent-platform/internal/adapters/github"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/native/codex"
	"path/filepath"
	"reflect"
	"testing"

	k8s "github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	storage "github.com/lorelum/agent-platform/internal/adapters/sqlite"
	connections "github.com/lorelum/agent-platform/internal/assembly/connections"
	config "github.com/lorelum/agent-platform/internal/settings"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestGitHubCreationBindingRecoveryAndSharedSecretPurge(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "github.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	acceptedCatalog, err := json.Marshal(codex.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	cs := fake.NewClientset()
	operator, err := k8s.NewClientWithClientset(cs, "agents")
	if err != nil {
		t.Fatal(err)
	}
	secrets := k8s.NewGitHubSecrets(operator)
	profile := connections.GitHubConfig{ID: "github-000000000001", Name: "shared", AccountID: 123, Login: "fixture", SecretName: "github-000000000001-oauth"}
	if err = store.CreateGitHubConfig(ctx, profile); err != nil {
		t.Fatal(err)
	}
	if err = secrets.WriteGitHubToken(ctx, profile.ID, []byte("synthetic-first")); err != nil {
		t.Fatal(err)
	}
	candidate := environment.ResidentCombination{Base: environment.ResidentImage{Repository: "example.invalid/resident", Tag: "baseline-v1.0"}, Agents: map[string]environment.ResidentImage{"codex": {Repository: "example.invalid/codex", Tag: "baseline-v1.0"}}}
	if err = store.SetResidentCandidate(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{K8sNamespace: "agents"}
	env := environment.NewService(store, operator, nil, nil, cfg, nil)
	configApp := agentconfig.NewApplication(store, nil, env, nil, nil)
	creator := controlplane.NewCreator(store, env, configApp, 0)
	creator.SetGitHubConfigService(connections.New(store, secrets, github.NewAccountChecker()))
	reconciler := environment.NewReconciler(env, nil)
	create := func(id string, capable bool, configID string) {
		t.Helper()
		candidate.GHVersion = ""
		if capable {
			candidate.GHVersion = connections.Version
		}
		if err := store.SetResidentCandidate(ctx, candidate); err != nil {
			t.Fatal(err)
		}
		container, _, err := store.CreateContainerIdempotent(ctx, &controlplane.CreateEnvironmentInput{Container: environment.Container{ID: id, Name: id, Framework: "codex", CatalogSnapshotJSON: string(acceptedCatalog), ResourcesJSON: `{"requests":{"cpu":"250m","memory":"512Mi"},"limits":{"cpu":"2","memory":"4Gi"}}`, ConfigJSON: `{}`}, ResidentAgents: []string{"codex"}, GitHubConfigID: configID}, id, id, 0)
		if err != nil {
			t.Fatal(err)
		}
		var refs environment.K8sRefs
		if err = json.Unmarshal([]byte(container.K8sRefsJSON), &refs); err != nil {
			t.Fatal(err)
		}
		secret := ""
		if configID != "" {
			secret = profile.SecretName
		}
		_, err = operator.Provision(ctx, environment.WorkerSpec{ContainerID: id, Name: id, Namespace: "agents", Framework: "codex", SecretRefs: []environment.SecretRef{{EnvVar: "PASEO_PASSWORD", SecretName: id + "-paseo-password", Key: "password"}}, Image: environment.ImageSpec{Repository: candidate.Base.Repository, Tag: candidate.Base.Tag}, AgentImages: map[string]environment.ImageSpec{"codex": {Repository: candidate.Agents["codex"].Repository, Tag: candidate.Agents["codex"].Tag}}, GHVersion: candidate.GHVersion, GitHubSecret: secret, WorkerContent: true, Resources: environment.ResourceSpec{Requests: environment.ResourceValues{CPU: "250m", Memory: "512Mi"}, Limits: environment.ResourceValues{CPU: "2", Memory: "4Gi"}}})
		if err != nil {
			t.Fatal(err)
		}
		refs.Complete = true
		if err = store.SetK8sRefs(ctx, id, refs); err != nil {
			t.Fatal(err)
		}
		if err = store.SetContainerStatus(ctx, id, "running"); err != nil {
			t.Fatal(err)
		}
	}
	deployment := func(id string) *appsv1.Deployment {
		t.Helper()
		dep, err := cs.AppsV1().Deployments("agents").Get(ctx, id, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return dep
	}
	secretName := func(dep *appsv1.Deployment) string {
		t.Helper()
		for _, mount := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
			if mount.Name == "github-auth" && (!mount.ReadOnly || mount.SubPath != "" || mount.MountPath != "/var/run/agent-platform/github") {
				t.Fatal("unsafe credential mount")
			}
		}
		for _, v := range dep.Spec.Template.Spec.Volumes {
			if v.Name == "github-auth" {
				if v.Secret != nil {
					return v.Secret.SecretName
				}
				if v.EmptyDir != nil {
					return ""
				}
			}
		}
		t.Fatal("missing authorization directory")
		return ""
	}
	create("ctr-legacy", false, "")
	candidate.GHVersion = connections.Version
	if err = store.SetResidentCandidate(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	creator.SetResidentReleaseSource(func(context.Context, string) (environment.ResidentRelease, error) {
		return environment.ResidentRelease{Combination: candidate}, nil
	})
	if _, _, err = creator.UpdateCombination(ctx, "ctr-legacy", "explicit", 0, true, "", candidate); err != nil {
		t.Fatal(err)
	}
	if err = reconciler.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	upgraded := deployment("ctr-legacy")
	if secretName(upgraded) != "" {
		t.Fatal("complete update implicitly authorized worker")
	}
	create("ctr-old", true, profile.ID)
	create("ctr-other", true, profile.ID)
	originalIdentity := deployment("ctr-old").Spec.Template.Spec.Volumes
	if secretName(deployment("ctr-old")) != profile.SecretName || secretName(deployment("ctr-other")) != profile.SecretName {
		t.Fatal("shared selection not supplied")
	}
	if _, err = operator.InspectWorker(ctx, "ctr-other"); !errors.Is(err, environment.ErrIncomplete) {
		t.Fatal("adoption guessed a shared authorization selection")
	}
	candidate.GHVersion = ""
	if err = store.SetResidentCandidate(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	if _, _, err = creator.UpdateCombination(ctx, "ctr-other", "unsupported-target", 0, true, "", candidate); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("authorized worker admitted a target without managed gh")
	}
	if err = store.DeleteGitHubConfig(ctx, profile.ID); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("shared configuration deletion was not guarded")
	}
	cs.ClearActions()
	if err = secrets.WriteGitHubToken(ctx, profile.ID, []byte("synthetic-current")); err != nil {
		t.Fatal(err)
	}
	for _, a := range cs.Actions() {
		if a.GetResource().Resource != "secrets" {
			t.Fatal("rotation touched worker resources")
		}
	}
	// Seed the existing released state; no fake IPC readiness is used to claim a
	// live wake. Resource restoration below exercises the real reconciler.
	if err = store.SetContainerStatus(ctx, "ctr-old", "released"); err != nil {
		t.Fatal(err)
	}
	if err = cs.AppsV1().Deployments("agents").Delete(ctx, "ctr-old", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err = reconciler.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	restored := deployment("ctr-old")
	if *restored.Spec.Replicas != 0 || secretName(restored) != profile.SecretName {
		t.Fatal("released replacement lost original selection or woke worker")
	}
	for _, oldVolume := range originalIdentity {
		if oldVolume.PersistentVolumeClaim == nil && oldVolume.Name != "paseo-identity" {
			continue
		}
		found := false
		for _, v := range restored.Spec.Template.Spec.Volumes {
			if reflect.DeepEqual(v, oldVolume) {
				found = true
			}
		}
		if !found {
			t.Fatal("recovery changed retained data or identity")
		}
	}
	if token, err := secrets.ReadGitHubToken(ctx, profile.ID); err != nil || string(token) != "synthetic-current" {
		t.Fatal("recovery did not retain current shared credential")
	}
	if err = env.Purge(ctx, "ctr-old"); err != nil {
		t.Fatal(err)
	}
	if secretName(deployment("ctr-other")) != profile.SecretName {
		t.Fatal("purge disturbed another worker")
	}
	if _, err = cs.CoreV1().Secrets("agents").Get(ctx, profile.SecretName, metav1.GetOptions{}); err != nil {
		t.Fatal("purge deleted shared credential")
	}
	if err = store.SetContainerStatus(ctx, "ctr-other", "released"); err != nil {
		t.Fatal(err)
	}
	if err = env.Purge(ctx, "ctr-other"); err != nil {
		t.Fatal(err)
	}
	if err = store.DeleteGitHubConfig(ctx, profile.ID); err != nil {
		t.Fatal(err)
	}
}
