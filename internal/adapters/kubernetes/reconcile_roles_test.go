package k8s

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/environment"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

func TestReconcileSuppliesNewRoleBeforeChangingDeployment(t *testing.T) {
	for _, failure := range []string{"", "create", "foreign", "missing-old"} {
		t.Run(failure, func(t *testing.T) {
			ctx := context.Background()
			c, cs, spec, refs := retainedWorker(t, false)
			before, err := cs.AppsV1().Deployments(spec.Namespace).Get(ctx, refs.Deployment, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			models := []byte("providers: {}\n")
			secrets, err := NewOMPSecrets(c)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := secrets.EnsureInstanceModels(ctx, spec.ContainerID, models); err != nil {
				t.Fatal(err)
			}
			spec.AgentImages["omp"] = bothAgentSpec().AgentImages["omp"]
			spec.OMP = &environment.OMPProjection{ConfigYAML: "{}\n", ConfigSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("{}\n"))), ModelsSHA256: fmt.Sprintf("%x", sha256.Sum256(models))}
			refs.VolumeClaims["omp-state"] = spec.ContainerID + "-omp-state"
			spec.ExistingRefs = &refs
			failCreate := failure == "create"
			cs.PrependReactor("create", "persistentvolumeclaims", func(a k8stesting.Action) (bool, runtime.Object, error) {
				if failCreate {
					return true, nil, fmt.Errorf("injected PVC create failure")
				}
				return false, nil, nil
			})
			if failure == "foreign" {
				_, err := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Create(ctx, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: refs.VolumeClaims["omp-state"], Labels: map[string]string{LabelContainerID: "another"}}}, metav1.CreateOptions{})
				if err != nil {
					t.Fatal(err)
				}
			}
			if failure == "missing-old" {
				if err := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Delete(ctx, refs.VolumeClaims["workspace"], metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			cs.ClearActions()
			_, err = c.Reconcile(ctx, spec)
			if failure != "" {
				if err == nil {
					t.Fatal("unsafe target accepted")
				}
				after, getErr := cs.AppsV1().Deployments(spec.Namespace).Get(ctx, refs.Deployment, metav1.GetOptions{})
				if getErr != nil || !reflect.DeepEqual(before.Spec.Template, after.Spec.Template) {
					t.Fatalf("failed supply changed Pod target: %v", getErr)
				}
				for _, action := range cs.Actions() {
					if action.GetVerb() == "update" && action.GetResource().Resource == "deployments" {
						t.Fatal("Deployment updated before PVC validation")
					}
					if failure == "missing-old" && action.GetVerb() == "create" && action.GetResource().Resource == "persistentvolumeclaims" {
						t.Fatal("missing retained data was recreated")
					}
				}
				if failure != "create" {
					return
				}
				failCreate = false
				cs.ClearActions()
				if _, err = c.Reconcile(ctx, spec); err != nil {
					t.Fatalf("retry did not converge: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			created, updated := -1, -1
			for i, action := range cs.Actions() {
				if action.GetVerb() == "create" && action.GetResource().Resource == "persistentvolumeclaims" {
					created = i
				}
				if action.GetVerb() == "update" && action.GetResource().Resource == "deployments" {
					updated = i
				}
			}
			if created < 0 || updated <= created {
				t.Fatalf("supply/update order: create=%d update=%d", created, updated)
			}
			if _, err := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Get(ctx, refs.VolumeClaims["omp-state"], metav1.GetOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Reconcile(ctx, spec); err != nil {
				t.Fatalf("repeat reconcile: %v", err)
			}
		})
	}
}

func TestProvisionSelectedAgentsHaveOnlySuppliedClaims(t *testing.T) {
	for _, selection := range []string{"codex", "both", "omp"} {
		t.Run(selection, func(t *testing.T) {
			ctx := context.Background()
			c, cs := newFakeOperator(t)
			spec := testSpec()
			if selection != "codex" {
				spec = bothAgentSpec()
				models := []byte("providers: {}\n")
				spec.OMP.ModelsSHA256 = fmt.Sprintf("%x", sha256.Sum256(models))
				secrets, err := NewOMPSecrets(c)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := secrets.EnsureInstanceModels(ctx, spec.ContainerID, models); err != nil {
					t.Fatal(err)
				}
			}
			if selection == "omp" {
				delete(spec.AgentImages, "codex")
			}
			refs, err := c.Provision(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			dep, err := cs.AppsV1().Deployments(spec.Namespace).Get(ctx, refs.Deployment, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			roles, err := residentVolumeClaims(dep.Spec.Template.Spec)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(roles, refs.VolumeClaims) {
				t.Fatalf("actual roles=%v returned=%v", roles, refs.VolumeClaims)
			}
			for _, volume := range dep.Spec.Template.Spec.Volumes {
				if volume.PersistentVolumeClaim == nil {
					continue
				}
				if _, err := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Get(ctx, volume.PersistentVolumeClaim.ClaimName, metav1.GetOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			cm, err := cs.CoreV1().ConfigMaps(spec.Namespace).Get(ctx, refs.ConfigMap, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			_, codexSelected := spec.AgentImages["codex"]
			_, codexInput := cm.Data[CMKeyConfigTOML]
			_, codexRole := roles["codex-home"]
			if codexInput != codexSelected || codexRole != codexSelected {
				t.Fatal("unselected Codex has native input or storage")
			}
			if len(dep.Spec.Template.Spec.Containers) != 1 || dep.Spec.Template.Spec.Containers[0].Name != "codex" {
				t.Fatal("shared main-container identity changed")
			}
		})
	}
}

func TestInspectRejectsUnprovableOMPAdoptionWithoutWrites(t *testing.T) {
	for _, evidence := range []string{"both", "asset-only", "state-only"} {
		t.Run(evidence, func(t *testing.T) {
			ctx := context.Background()
			c, cs := newFakeOperator(t)
			spec := bothAgentSpec()
			bundle, err := renderWorker(spec)
			if err != nil {
				t.Fatal(err)
			}
			if evidence == "state-only" {
				bundle.Deployment.Spec.Template.Spec.InitContainers = bundle.Deployment.Spec.Template.Spec.InitContainers[:1]
			}
			if evidence == "asset-only" {
				mounts := bundle.Deployment.Spec.Template.Spec.Containers[0].VolumeMounts
				for i, mount := range mounts {
					if mount.Name == "omp-state" {
						mounts = append(mounts[:i], mounts[i+1:]...)
						break
					}
				}
				bundle.Deployment.Spec.Template.Spec.Containers[0].VolumeMounts = mounts
			}
			if _, err := cs.AppsV1().Deployments(spec.Namespace).Create(ctx, &bundle.Deployment, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := cs.CoreV1().Services(spec.Namespace).Create(ctx, &bundle.Service, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			cs.ClearActions()
			if _, err := c.InspectWorker(ctx, spec.ContainerID); !errors.Is(err, environment.ErrIncomplete) {
				t.Fatalf("unprovable OMP state accepted: %v", err)
			}
			assertNoRetainedWrites(t, cs)
		})
	}
}
