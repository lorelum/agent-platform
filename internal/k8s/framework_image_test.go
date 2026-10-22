package k8s

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The official client-go fake verifies actual Deployment writes, rather than
// merely asserting the renderer's calculated image.
func TestFrameworkImageProvisionAndReconcileReleased(t *testing.T) {
	client, cs := newFakeOperator(t)
	ctx := context.Background()
	spec := testSpec()
	spec.Image.Repository = "registry.internal:5000/codex-worker"
	spec.Image.Tag = "baseline-v2.16"
	if _, err := client.Provision(ctx, spec); err != nil {
		t.Fatal(err)
	}
	dep, err := cs.AppsV1().Deployments(spec.Namespace).Get(ctx, spec.ContainerID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := dep.Spec.Template.Spec.Containers[0].Image; got != "registry.internal:5000/codex-worker:baseline-v2.16" {
		t.Fatalf("provision image: %q", got)
	}

	// An explicit instance target update may change released templates without waking.
	spec.Image.Tag = "baseline-v2.17"
	zero := int32(0)
	spec.Replicas = &zero
	result, err := client.Reconcile(ctx, spec)
	if err != nil || !result.Changed {
		t.Fatalf("reconcile: %+v %v", result, err)
	}
	dep, err = cs.AppsV1().Deployments(spec.Namespace).Get(ctx, spec.ContainerID, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := dep.Spec.Template.Spec.Containers[0].Image; got != "registry.internal:5000/codex-worker:baseline-v2.17" {
		t.Fatalf("released image: %q", got)
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 0 {
		t.Fatalf("released replicas: %v", dep.Spec.Replicas)
	}
}
