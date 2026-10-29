package k8s_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lorelum/agent-platform/internal/config"
	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/resident"
	"github.com/lorelum/agent-platform/internal/storage"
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
	cs := fake.NewClientset()
	operator, err := k8s.NewClientWithClientset(cs, "agents")
	if err != nil {
		t.Fatal(err)
	}
	candidate := storage.ResidentCombination{Base: storage.ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: "baseline-v1.0"}, Agents: map[string]storage.ResidentImage{"codex": {Repository: "ghcr.io/example/codex-assets", Tag: "baseline-v1.0"}}}
	if err := store.SetResidentCandidate(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	container, _, err := store.CreateContainerIdempotent(ctx, &storage.Container{ID: "ctr-integration", Name: "integration", Framework: "codex", ResourcesJSON: `{"requests":{"cpu":"250m","memory":"512Mi"},"limits":{"cpu":"2","memory":"4Gi"}}`, ConfigJSON: `{}`}, "create", "hash", 0)
	if err != nil {
		t.Fatal(err)
	}
	var saved storage.K8sRefs
	if err := json.Unmarshal([]byte(container.K8sRefsJSON), &saved); err != nil {
		t.Fatal(err)
	}
	refs, err := operator.Provision(ctx, k8s.WorkerSpec{ContainerID: container.ID, Name: container.Name, Namespace: "agents", Framework: "codex", Image: k8s.ImageSpec{Repository: candidate.Base.Repository, Tag: candidate.Base.Tag}, AgentImages: map[string]k8s.ImageSpec{"codex": {Repository: candidate.Agents["codex"].Repository, Tag: candidate.Agents["codex"].Tag}}, WorkerContent: saved.VolumeClaims["worker-content"] != "", Resources: k8s.ResourceSpec{Requests: k8s.ResourceValues{CPU: "250m", Memory: "512Mi"}, Limits: k8s.ResourceValues{CPU: "2", Memory: "4Gi"}}, Config: k8s.ConfigProjection{DesiredConfigJSON: `{}`}})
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
	creator := resident.NewCreator(store, operator, nil, nil, &config.Config{K8sNamespace: "agents", WorkerSecretName: "happy-secrets"}, nil)
	reconciler := resident.NewReconciler(creator, nil)
	if err := reconciler.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	original, err := cs.AppsV1().Deployments("agents").Get(ctx, refs.Deployment, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	candidate.Base.Tag = "baseline-v2.0"
	candidate.Agents["codex"] = storage.ResidentImage{Repository: "ghcr.io/example/codex-assets", Tag: "baseline-v2.1"}
	if err := store.SetResidentCandidate(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateFrameworkImage(ctx, &storage.FrameworkImage{Framework: "codex", Repository: "ghcr.io/example/obsolete", Tag: "baseline-v9.0"}); err != nil {
		t.Fatal(err)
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
	if _, _, err := creator.UpdateCombination(ctx, container.ID, "explicit-update", 0, false, ""); err != nil {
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
	if *restored.Spec.Replicas != 0 || restored.Spec.Template.Spec.Containers[0].Image != "ghcr.io/example/resident-worker:baseline-v2.0" {
		t.Fatalf("released restore upgraded or woke instance: %+v", restored.Spec)
	}
	if err := store.DeleteFrameworkImage(ctx, "codex"); err != nil {
		t.Fatalf("obsolete resident mapping retained as second authority: %v", err)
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
			spec := k8s.WorkerSpec{
				ContainerID: "ctr-import", Name: "import", Namespace: "agents", Framework: "codex",
				Image:       k8s.ImageSpec{Repository: "example.invalid/resident", Tag: "baseline-v1.0"},
				AgentImages: map[string]k8s.ImageSpec{"codex": {Repository: "example.invalid/codex", Tag: "baseline-v1.0"}},
				Resources: k8s.ResourceSpec{
					Requests: k8s.ResourceValues{CPU: "250m", Memory: "512Mi"},
					Limits:   k8s.ResourceValues{CPU: "2", Memory: "4Gi"},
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
			if err := resident.AdoptExisting(ctx, store, operator, operator, spec.ContainerID, nil); err == nil {
				t.Fatal("malformed configuration was accepted")
			}
			if _, err := store.GetContainer(ctx, spec.ContainerID); !errors.Is(err, storage.ErrNotFound) {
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
