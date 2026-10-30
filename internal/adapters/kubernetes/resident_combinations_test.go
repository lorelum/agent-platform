package k8s

import (
	"context"
	"errors"
	"github.com/lorelum/agent-platform/internal/environment"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestSplitResidentRestoresMissingDeploymentWithoutRecreatingData(t *testing.T) {
	c, cs, spec, refs := retainedWorker(t, true)
	ctx := context.Background()
	beforePVCs := map[string]corev1.PersistentVolumeClaim{}
	for role, name := range refs.VolumeClaims {
		pvc, err := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		pvc.UID = types.UID("original-" + role)
		pvc.Spec.VolumeName = "original-volume-" + role
		if _, err := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Update(ctx, pvc, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		beforePVCs[name] = *pvc
	}
	identity, err := cs.CoreV1().Secrets(spec.Namespace).Get(ctx, refs.IdentitySecret, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.AppsV1().Deployments(spec.Namespace).Delete(ctx, refs.Deployment, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	// The unclassified inventory is deliberately absent; recovery must use roles.
	refs.PVCs = nil
	cs.ClearActions()
	if _, err := c.Resume(ctx, spec, refs); err != nil {
		t.Fatal(err)
	}
	dep, err := cs.AppsV1().Deployments(spec.Namespace).Get(ctx, refs.Deployment, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod := dep.Spec.Template.Spec
	if *dep.Spec.Replicas != 1 || pod.Containers[0].Image != spec.Image.Repository+":"+spec.Image.Tag {
		t.Fatalf("wrong restored target: %+v", dep.Spec)
	}
	if len(pod.InitContainers) != 1 || pod.InitContainers[0].Image != spec.AgentImages["codex"].Repository+":"+spec.AgentImages["codex"].Tag {
		t.Fatalf("wrong selected asset: %+v", pod.InitContainers)
	}
	if !reflect.DeepEqual(volumeClaims(pod.Volumes), refs.VolumeClaims) {
		t.Fatalf("role references lost: %+v", pod.Volumes)
	}
	for _, a := range cs.Actions() {
		if a.GetResource().Resource == "persistentvolumeclaims" && a.GetVerb() != "get" {
			t.Fatalf("data recreated or changed: %v", a)
		}
	}
	for name, before := range beforePVCs {
		got, err := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil || !reflect.DeepEqual(*got, before) {
			t.Fatalf("original claim changed: %s %+v %v", name, got, err)
		}
	}
	after, err := cs.CoreV1().Secrets(spec.Namespace).Get(ctx, refs.IdentitySecret, metav1.GetOptions{})
	if err != nil || !reflect.DeepEqual(after, identity) {
		t.Fatalf("identity changed: %+v %v", after, err)
	}
	// Only original referenced data and identity are authorized purge targets.
	if _, err := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Create(ctx, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Labels: map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: "other", LabelWorker: "other"}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteWithPVCs(ctx, refs); err != nil {
		t.Fatal(err)
	}
	for _, name := range refs.VolumeClaims {
		if _, err := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Get(ctx, name, metav1.GetOptions{}); err == nil {
			t.Fatalf("retained claim survived purge: %s", name)
		}
	}
	if _, err := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Get(ctx, "unrelated", metav1.GetOptions{}); err != nil {
		t.Fatalf("unrelated claim deleted: %v", err)
	}
}

func TestMissingDeploymentRecoveryRequiresOriginalPVCAndIdentity(t *testing.T) {
	for _, missing := range []string{"workspace", "identity"} {
		t.Run(missing, func(t *testing.T) {
			c, cs, spec, refs := retainedWorker(t, true)
			ctx := context.Background()
			if err := cs.AppsV1().Deployments(spec.Namespace).Delete(ctx, refs.Deployment, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			if missing == "identity" {
				if err := cs.CoreV1().Secrets(spec.Namespace).Delete(ctx, refs.IdentitySecret, metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Delete(ctx, refs.VolumeClaims[missing], metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			cs.ClearActions()
			if _, err := c.Resume(ctx, spec, refs); !errors.Is(err, environment.ErrObjectNotFound) {
				t.Fatalf("missing original dependency: %v", err)
			}
			assertNoRetainedWrites(t, cs)
		})
	}
}

func TestLegacyFactsEvidenceMatrixDoesNotMutateCluster(t *testing.T) {
	for _, state := range []string{"running", "released", "deployment-missing"} {
		for _, complete := range []bool{false, true} {
			t.Run(state+map[bool]string{false: "-insufficient", true: "-verified"}[complete], func(t *testing.T) {
				c, cs, spec, refs := retainedWorker(t, true)
				ctx := context.Background()
				dep, err := cs.AppsV1().Deployments(spec.Namespace).Get(ctx, refs.Deployment, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				oldImage := "ghcr.io/example/old-worker:baseline-v1.0"
				dep.Spec.Template.Spec.InitContainers = nil
				dep.Spec.Template.Spec.Containers[0].Image = oldImage
				if state == "running" {
					dep.Spec.Replicas = int32Ptr(1)
				}
				if _, err := cs.AppsV1().Deployments(spec.Namespace).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
				var external *environment.ResourceFacts
				if state == "running" && complete {
					pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "observed-old", Namespace: spec.Namespace, UID: "old-pod-uid", Labels: dep.Spec.Template.Labels}, Spec: dep.Spec.Template.Spec, Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "codex", ImageID: "containerd://observed-digest", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
					if _, err := cs.CoreV1().Pods(spec.Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
						t.Fatal(err)
					}
				}
				if state == "deployment-missing" {
					if err := cs.AppsV1().Deployments(spec.Namespace).Delete(ctx, refs.Deployment, metav1.DeleteOptions{}); err != nil {
						t.Fatal(err)
					}
				}
				if state != "running" && complete {
					external = &environment.ResourceFacts{Refs: refs, Image: oldImage, Evidence: "verified backup from maintenance window"}
				}
				cs.ClearActions()
				facts, err := c.CollectResidentFacts(ctx, spec.ContainerID, refs, state == "released", external)
				if complete {
					if err != nil {
						t.Fatal(err)
					}
					if facts.Image != oldImage || !reflect.DeepEqual(facts.Refs.VolumeClaims, refs.VolumeClaims) || facts.Refs.IdentitySecret != refs.IdentitySecret || facts.Evidence == "" {
						t.Fatalf("lost verified facts: %+v", facts)
					}
				} else if !errors.Is(err, environment.ErrIncomplete) {
					t.Fatalf("unproven image accepted (template is not history): %+v %v", facts, err)
				}
				assertNoRetainedWrites(t, cs)
			})
		}
	}
}

func TestResidentFactsSelectsTheConfigurationRole(t *testing.T) {
	c, cs, spec, refs := retainedWorker(t, true)
	ctx := context.Background()
	dep, err := cs.AppsV1().Deployments(spec.Namespace).Get(ctx, refs.Deployment, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	extra := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "extra-config", Namespace: spec.Namespace, Labels: platformLabels(spec)}}
	if _, err := cs.CoreV1().ConfigMaps(spec.Namespace).Create(ctx, extra, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	dep.Spec.Template.Spec.Volumes = append(dep.Spec.Template.Spec.Volumes, corev1.Volume{Name: "extra-config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: extra.Name}}}})
	if _, err := cs.AppsV1().Deployments(spec.Namespace).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	cs.ClearActions()
	facts, err := c.CollectResidentFacts(ctx, spec.ContainerID, refs, true, &environment.ResourceFacts{Image: "ghcr.io/example/legacy:baseline-v1.0", Evidence: "verified pre-release observation"})
	if err != nil {
		t.Fatal(err)
	}
	if facts.Refs.ConfigMap != refs.ConfigMap {
		t.Fatalf("extra projection replaced the native configuration role: got %q want %q", facts.Refs.ConfigMap, refs.ConfigMap)
	}
	assertNoRetainedWrites(t, cs)
}
