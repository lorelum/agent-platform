package k8s_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane"
	execenv "github.com/lorelum/agent-platform/internal/execution/environment"
	"github.com/lorelum/agent-platform/internal/native/codex"

	k8s "github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	storage "github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/environment"
	config "github.com/lorelum/agent-platform/internal/settings"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestResidentCandidateAndMappingDoNotUpgradeExistingWorker(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "resident.db"))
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
	candidate := environment.ResidentCombination{Base: environment.ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: "baseline-v1.0"}, Agents: map[string]environment.ResidentImage{"codex": {Repository: "ghcr.io/example/codex-assets", Tag: "baseline-v1.0"}}}
	if err := store.SetResidentCandidate(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	container, _, err := store.CreateContainerIdempotent(ctx, &controlplane.CreateEnvironmentInput{Container: environment.Container{ID: "ctr-integration", Name: "integration", Framework: "codex", CatalogSnapshotJSON: string(acceptedCatalog), ResourcesJSON: `{"requests":{"cpu":"250m","memory":"512Mi"},"limits":{"cpu":"2","memory":"4Gi"}}`, ConfigJSON: `{}`}, ResidentAgents: []string{"codex"}}, "create", "hash", 0)
	if err != nil {
		t.Fatal(err)
	}
	var saved environment.K8sRefs
	if err := json.Unmarshal([]byte(container.K8sRefsJSON), &saved); err != nil {
		t.Fatal(err)
	}
	refs, err := operator.Provision(ctx, environment.WorkerSpec{ContainerID: container.ID, Name: container.Name, Namespace: "agents", Framework: "codex", SecretRefs: []environment.SecretRef{{EnvVar: "PASEO_PASSWORD", SecretName: container.ID + "-paseo-password", Key: "password"}}, Image: environment.ImageSpec{Repository: candidate.Base.Repository, Tag: candidate.Base.Tag}, AgentImages: map[string]environment.ImageSpec{"codex": {Repository: candidate.Agents["codex"].Repository, Tag: candidate.Agents["codex"].Tag}}, WorkerContent: saved.VolumeClaims["worker-content"] != "", Resources: environment.ResourceSpec{Requests: environment.ResourceValues{CPU: "250m", Memory: "512Mi"}, Limits: environment.ResourceValues{CPU: "2", Memory: "4Gi"}}, Config: environment.ConfigProjection{DesiredConfigJSON: `{}`}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(refs.VolumeClaims, saved.VolumeClaims) {
		t.Fatalf("fixture provision differs from accepted persistent volumes: provisioned=%v accepted=%v", refs.VolumeClaims, saved.VolumeClaims)
	}
	saved.Complete = true
	if err := store.SetK8sRefs(ctx, container.ID, saved); err != nil {
		t.Fatal(err)
	}
	if err := store.SetContainerStatus(ctx, container.ID, "running"); err != nil {
		t.Fatal(err)
	}
	env := environment.NewService(store, operator, nil, nil, &config.Config{K8sNamespace: "agents"}, nil)
	configApp := agentconfig.NewApplication(store, nil, env, nil, nil)
	creator := controlplane.NewCreator(store, env, configApp, 0)
	reconciler := environment.NewReconciler(env, nil)
	if err := reconciler.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	original, err := cs.AppsV1().Deployments("agents").Get(ctx, refs.Deployment, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	envVars := &original.Spec.Template.Spec.Containers[0].Env
	*envVars = slices.DeleteFunc(*envVars, func(env corev1.EnvVar) bool { return env.Name == "POD_UID" })
	if _, err := cs.AppsV1().Deployments("agents").Update(ctx, original, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	candidate.Base.Tag = "baseline-v2.0"
	candidate.Agents["codex"] = environment.ResidentImage{Repository: "ghcr.io/example/codex-assets", Tag: "baseline-v2.1"}
	if err := store.SetResidentCandidate(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateFrameworkImage(ctx, &execenv.FrameworkImage{Framework: "codex", Repository: "ghcr.io/example/obsolete", Tag: "baseline-v9.0"}); !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("retired resident mapping accepted: %v", err)
	}
	cs.ClearActions()
	if err := reconciler.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	unchanged, err := cs.AppsV1().Deployments("agents").Get(ctx, refs.Deployment, metav1.GetOptions{})
	if err != nil || !reflect.DeepEqual(unchanged.Spec.Template, original.Spec.Template) {
		t.Fatalf("shared publication rolled resident: %v", err)
	}
	for _, action := range cs.Actions() {
		if action.GetVerb() == "update" && action.GetResource().Resource == "deployments" {
			t.Fatalf("publication wrote old Pod template: %v", action)
		}
	}
	if _, _, err := creator.ConfirmCombination(ctx, container.ID, "explicit-update", 0, candidate, "update"); err != nil {
		t.Fatal(err)
	}
	if err := reconciler.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	updated, err := cs.AppsV1().Deployments("agents").Get(ctx, refs.Deployment, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Spec.Template.Spec.Containers[0].Image != candidate.Base.Repository+":"+candidate.Base.Tag || updated.Spec.Template.Spec.InitContainers[0].Image != candidate.Agents["codex"].Repository+":"+candidate.Agents["codex"].Tag {
		t.Fatalf("explicit update did not install whole target: %+v", updated.Spec.Template.Spec)
	}
	if !slices.ContainsFunc(updated.Spec.Template.Spec.Containers[0].Env, func(env corev1.EnvVar) bool {
		return env.Name == "POD_UID" && env.ValueFrom != nil && env.ValueFrom.FieldRef != nil && env.ValueFrom.FieldRef.FieldPath == "metadata.uid"
	}) {
		t.Fatal("explicit update did not add the Pod identity to the replacement")
	}
	if err := operator.Scale(ctx, refs, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.SetContainerStatus(ctx, container.ID, "released"); err != nil {
		t.Fatal(err)
	}
	candidate.Base.Tag = "baseline-v3.0"
	if err := store.SetResidentCandidate(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	if _, _, err := creator.ConfirmCombination(ctx, container.ID, "released-update", 1, candidate, "update"); err != nil {
		t.Fatal(err)
	}
	if err := reconciler.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	released, err := cs.AppsV1().Deployments("agents").Get(ctx, refs.Deployment, metav1.GetOptions{})
	if err != nil || released.Spec.Replicas == nil || *released.Spec.Replicas != 0 || released.Spec.Template.Spec.Containers[0].Image != "ghcr.io/example/resident-worker:baseline-v3.0" {
		t.Fatalf("released update did not apply the new template at zero replicas: %v", err)
	}
	candidate.Base.Tag = "baseline-v4.0"
	if err := store.SetResidentCandidate(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	// Restart/recovery use the accepted instance, not this new publication.
	if err := cs.AppsV1().Deployments("agents").Delete(ctx, refs.Deployment, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := reconciler.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	restored, err := cs.AppsV1().Deployments("agents").Get(ctx, refs.Deployment, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if *restored.Spec.Replicas != 0 || restored.Spec.Template.Spec.Containers[0].Image != "ghcr.io/example/resident-worker:baseline-v3.0" {
		t.Fatalf("released restore upgraded or woke instance: %+v", restored.Spec)
	}
}

func TestAdoptRejectsMalformedConfigWithoutMutation(t *testing.T) {
	for _, key := range []string{k8s.CMKeyModelCatalogJSON, k8s.CMKeyPaseoConfigJSON, k8s.CMKeyDesiredConfigJSON} {
		t.Run(key, func(t *testing.T) {
			ctx := context.Background()
			store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "adopt.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			cs := fake.NewClientset()
			operator, err := k8s.NewClientWithClientset(cs, "agents")
			if err != nil {
				t.Fatal(err)
			}
			spec := environment.WorkerSpec{
				ContainerID: "ctr-import", Name: "import", Namespace: "agents", Framework: "codex",
				Image:       environment.ImageSpec{Repository: "example.invalid/resident", Tag: "baseline-v1.0"},
				AgentImages: map[string]environment.ImageSpec{"codex": {Repository: "example.invalid/codex", Tag: "baseline-v1.0"}},
				Resources: environment.ResourceSpec{
					Requests: environment.ResourceValues{CPU: "250m", Memory: "512Mi"},
					Limits:   environment.ResourceValues{CPU: "2", Memory: "4Gi"},
				},
			}
			refs, err := operator.Provision(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			cm, err := cs.CoreV1().ConfigMaps(spec.Namespace).Get(ctx, refs.ConfigMap, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			cm.Data[key] = "{invalid"
			if _, err := cs.CoreV1().ConfigMaps(spec.Namespace).Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			cs.ClearActions()
			if err := environment.AdoptExisting(ctx, store, operator, operator, spec.ContainerID, nil); err == nil {
				t.Fatal("malformed configuration was accepted")
			}
			if _, err := store.GetContainer(ctx, spec.ContainerID); !errors.Is(err, apperr.ErrNotFound) {
				t.Fatalf("failed adoption wrote a record: %v", err)
			}
			for _, action := range cs.Actions() {
				if verb := action.GetVerb(); verb != "get" && verb != "list" {
					t.Fatalf("failed adoption mutated %s %s", verb, action.GetResource().Resource)
				}
			}
		})
	}
}
