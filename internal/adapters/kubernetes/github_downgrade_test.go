package k8s_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/adapters/github"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
	"path/filepath"
	"testing"

	k8s "github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	storage "github.com/lorelum/agent-platform/internal/adapters/sqlite"
	connections "github.com/lorelum/agent-platform/internal/assembly/connections"
	config "github.com/lorelum/agent-platform/internal/settings"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestGitHubDowngradeRemovesAuthorizationAndCapability(t *testing.T) {
	for _, connected := range []bool{true, false} {
		t.Run(fmt.Sprintf("connected_%v", connected), func(t *testing.T) {
			ctx := context.Background()
			store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "github.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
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
			if err = secrets.WriteGitHubToken(ctx, profile.ID, []byte("synthetic-review")); err != nil {
				t.Fatal(err)
			}
			candidate := environment.ResidentCombination{Base: environment.ResidentImage{Repository: "example.invalid/resident", Tag: "baseline-v1.0"}, Agents: map[string]environment.ResidentImage{"codex": {Repository: "example.invalid/codex", Tag: "baseline-v1.0"}}, GHVersion: connections.Version}
			if err = store.SetResidentCandidate(ctx, candidate); err != nil {
				t.Fatal(err)
			}
			env := environment.NewService(store, operator, nil, nil, &config.Config{K8sNamespace: "agents", WorkerSecretName: "happy-secrets"}, nil)
			configApp := agentconfig.NewApplication(store, nil, env, nil, nil)
			creator := controlplane.NewCreator(store, env, configApp, agentconfig.NewCodexService(store), 0)
			creator.SetGitHubConfigService(connections.New(store, secrets, github.NewAccountChecker()))
			reconciler := environment.NewReconciler(env, nil)
			id := "ctr-downgrade"
			container, _, err := store.CreateContainerIdempotent(ctx, &controlplane.CreateEnvironmentInput{Container: environment.Container{ID: id, Name: id, Framework: "codex", ResourcesJSON: `{"requests":{"cpu":"250m","memory":"512Mi"},"limits":{"cpu":"2","memory":"4Gi"}}`, ConfigJSON: `{}`}, ResidentAgents: []string{"codex"}}, id, id, 0)
			if err != nil {
				t.Fatal(err)
			}
			var refs environment.K8sRefs
			if err = json.Unmarshal([]byte(container.K8sRefsJSON), &refs); err != nil {
				t.Fatal(err)
			}
			_, err = operator.Provision(ctx, environment.WorkerSpec{ContainerID: id, Name: id, Namespace: "agents", Framework: "codex", Image: environment.ImageSpec{Repository: candidate.Base.Repository, Tag: candidate.Base.Tag}, AgentImages: map[string]environment.ImageSpec{"codex": {Repository: candidate.Agents["codex"].Repository, Tag: candidate.Agents["codex"].Tag}}, GHVersion: candidate.GHVersion, WorkerContent: true, Resources: environment.ResourceSpec{Requests: environment.ResourceValues{CPU: "250m", Memory: "512Mi"}, Limits: environment.ResourceValues{CPU: "2", Memory: "4Gi"}}})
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
			revision := int64(0)
			if connected {
				if err = creator.SelectGitHubConfig(ctx, id, profile.ID, revision, true); err != nil {
					t.Fatal(err)
				}
				revision++
				if err = reconciler.ReconcileOnce(ctx); err != nil {
					t.Fatal(err)
				}
				if err = creator.SelectGitHubConfig(ctx, id, "", revision, true); err != nil {
					t.Fatal(err)
				}
				revision++ // Intentionally do not reconcile the accepted disconnect.
			}
			dep, err := cs.AppsV1().Deployments("agents").Get(ctx, id, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			dep.Spec.Template.Annotations["example.invalid/user-note"] = "preserved"
			dep.Spec.Template.Spec.Volumes = append(dep.Spec.Template.Spec.Volumes, corev1.Volume{Name: "user-scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
			dep.Spec.Template.Spec.Containers[0].VolumeMounts = append(dep.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "user-scratch", MountPath: "/tmp/user-scratch"})
			if _, err = cs.AppsV1().Deployments("agents").Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			candidate.GHVersion = ""
			candidate.Base.Tag = "baseline-v0.9"
			if err = store.SetResidentCandidate(ctx, candidate); err != nil {
				t.Fatal(err)
			}
			if _, _, err = creator.UpdateCombination(ctx, id, "downgrade", revision, true, ""); err != nil {
				t.Fatal(err)
			}
			cs.PrependReactor("update", "deployments", func(action ktesting.Action) (bool, runtime.Object, error) {
				updated := action.(ktesting.UpdateAction).GetObject().(*appsv1.Deployment)
				volumes := map[string]bool{}
				for _, volume := range updated.Spec.Template.Spec.Volumes {
					volumes[volume.Name] = true
				}
				for _, ctn := range updated.Spec.Template.Spec.Containers {
					for _, mount := range ctn.VolumeMounts {
						if !volumes[mount.Name] {
							return true, nil, fmt.Errorf("mount %s refers to missing volume", mount.Name)
						}
					}
				}
				return false, nil, nil
			})
			if err = reconciler.ReconcileOnce(ctx); err != nil {
				t.Fatal(err)
			}
			dep, err = cs.AppsV1().Deployments("agents").Get(ctx, id, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if dep.Spec.Template.Spec.Containers[0].Image != "example.invalid/resident:baseline-v0.9" {
				t.Fatal("downgrade did not reach a valid Deployment")
			}
			if dep.Spec.Template.Annotations["agentplatform.io/gh-version"] != "" {
				t.Fatal("downgrade retained managed gh capability")
			}
			if dep.Spec.Template.Annotations["example.invalid/user-note"] != "preserved" {
				t.Fatal("downgrade removed an unmanaged annotation")
			}
			scratchVolume, scratchMount := false, false
			for _, volume := range dep.Spec.Template.Spec.Volumes {
				if volume.Name == "github-auth" {
					t.Fatal("downgrade retained authorization volume")
				}
				scratchVolume = scratchVolume || volume.Name == "user-scratch"
			}
			for _, mount := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
				if mount.Name == "github-auth" {
					t.Fatal("downgrade retained authorization mount")
				}
				scratchMount = scratchMount || mount.Name == "user-scratch"
			}
			if !scratchVolume || !scratchMount {
				t.Fatal("downgrade removed unmanaged scratch storage")
			}
			if _, err = cs.CoreV1().Secrets("agents").Get(ctx, profile.SecretName, metav1.GetOptions{}); err != nil {
				t.Fatal("downgrade deleted shared credentials")
			}
			if err = store.DeleteContainer(ctx, id); err != nil {
				t.Fatal(err)
			}
			if err = environment.AdoptExisting(ctx, store, operator, operator, id, nil); err != nil {
				t.Fatal(err)
			}
			if err = creator.SelectGitHubConfig(ctx, id, profile.ID, 0, true); !errors.Is(err, environment.ErrSpecDrift) {
				t.Fatalf("adopt restored removed capability: %v", err)
			}
		})
	}
}
