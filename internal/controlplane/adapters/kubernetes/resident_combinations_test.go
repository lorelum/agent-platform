package k8s

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"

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
	if v := volumeByName(pod.Volumes, "codex-program"); len(pod.InitContainers) != 0 || v == nil || v.Image == nil || v.Image.Reference != imageReference(spec.AgentImages["codex"]) {
		t.Fatalf("wrong restored asset: %+v", v)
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
