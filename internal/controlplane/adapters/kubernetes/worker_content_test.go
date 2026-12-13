package k8s

import (
	"context"
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestWorkerContentExplicitSupplyAndRetainedLoss(t *testing.T) {
	ctx := context.Background()
	client, cs, spec, refs := retainedWorker(t, false)
	spec.ExistingRefs = &refs
	if _, err := client.Reconcile(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Get(ctx, spec.ContainerID+"-worker-content", metav1.GetOptions{}); err == nil {
		t.Fatal("ordinary old-combination reconcile added shared volume")
	}
	refs.VolumeClaims["worker-content"] = spec.ContainerID + "-worker-content"
	spec.WorkerContent = true
	spec.WorkerContentPending = true
	result, err := client.Reconcile(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if result.Refs.VolumeClaims["worker-content"] != refs.VolumeClaims["worker-content"] {
		t.Fatal("new role not registered")
	}
	dep, err := cs.AppsV1().Deployments(spec.Namespace).Get(ctx, refs.Deployment, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	roles, err := residentVolumeClaims(dep.Spec.Template.Spec)
	if err != nil || roles["worker-content"] != refs.VolumeClaims["worker-content"] {
		t.Fatalf("shared mount absent: %v %v", roles, err)
	}
	for _, role := range []string{"workspace", "codex-home", "paseo-home"} {
		if roles[role] != refs.VolumeClaims[role] {
			t.Fatalf("existing role changed: %s", role)
		}
	}
	spec.WorkerContentPending = false
	if err := cs.Tracker().Delete(schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}, spec.Namespace, refs.VolumeClaims["worker-content"]); err != nil {
		t.Fatal(err)
	}
	cs.ClearActions()
	if _, err = client.Resume(ctx, spec, refs); !errors.Is(err, environment.ErrObjectNotFound) {
		t.Fatalf("lost original content volume recreated: %v", err)
	}
	assertNoRetainedWrites(t, cs)
}
func TestWorkerContentPendingCannotInventRecoveryWithoutDeployment(t *testing.T) {
	ctx := context.Background()
	client, cs, spec, refs := retainedWorker(t, false)
	spec.ExistingRefs = &refs
	refs.VolumeClaims["worker-content"] = spec.ContainerID + "-worker-content"
	spec.WorkerContent = true
	spec.WorkerContentPending = true
	if err := cs.Tracker().Delete(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}, spec.Namespace, refs.Deployment); err != nil {
		t.Fatal(err)
	}
	cs.ClearActions()
	if _, err := client.Reconcile(ctx, spec); !errors.Is(err, environment.ErrObjectNotFound) {
		t.Fatalf("pending role invented recovery: %v", err)
	}
	assertNoRetainedWrites(t, cs)
}
