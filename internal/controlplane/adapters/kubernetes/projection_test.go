package k8s

import (
	"encoding/json"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"
)

func TestProjectionHints(t *testing.T) {
	c, cs, spec, refs := retainedActionWorker(t, true)
	spec.ExistingRefs = &refs
	ctx := t.Context()
	pods := cs.CoreV1().Pods(spec.Namespace)
	for _, name := range []string{"worker", "managed", "id", "pending", "terminating", "target"} {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: ompInstanceSecretLabels(spec.ContainerID), ResourceVersion: "77"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
		switch name {
		case "worker":
			delete(p.Labels, LabelWorker)
		case "managed":
			delete(p.Labels, LabelManagedBy)
		case "id":
			delete(p.Labels, LabelContainerID)
		case "pending":
			p.Status.Phase = corev1.PodPending
		case "terminating":
			now := metav1.Now()
			p.DeletionTimestamp = &now
		}
		if _, err := pods.Create(ctx, p, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	var failure error
	patches := 0
	cs.PrependReactor("patch", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		patches++
		p := a.(k8stesting.PatchAction)
		var payload map[string]map[string]json.RawMessage
		if p.GetName() != "target" || p.GetPatchType() != types.MergePatchType || json.Unmarshal(p.GetPatch(), &payload) != nil || len(payload) != 1 || len(payload["metadata"]) != 2 || string(payload["metadata"]["resourceVersion"]) != `"77"` || string(payload["metadata"]["annotations"]) != `{"agentplatform.io/projection-sync":"77"}` {
			t.Fatalf("unsafe projection patch %s: %s", p.GetName(), p.GetPatch())
		}
		return failure != nil, nil, failure
	})
	resource := corev1.Resource("pods")
	for i, e := range []error{nil, apierrors.NewConflict(resource, "target", errors.New("changed")), apierrors.NewForbidden(resource, "target", errors.New("denied")), apierrors.NewNotFound(resource, "target")} {
		failure = e
		spec.OMPModelsChanged = i != 2
		if i == 1 {
			spec.Config.DesiredConfigJSON = `{"revision":2}`
		}
		if i == 2 {
			spec.Config.DesiredConfigJSON = `{"revision":3}`
		}
		if _, err := c.ReconcileConfig(ctx, spec); err != nil || patches != i+1 {
			t.Fatalf("round %d: patches=%d err=%v", i, patches, err)
		}
	}
	spec.OMPModelsChanged = false
	if _, err := c.ReconcileConfig(ctx, spec); err != nil || patches != 4 {
		t.Fatalf("unchanged: patches=%d err=%v", patches, err)
	}
	maps := cs.CoreV1().ConfigMaps(spec.Namespace)
	cm, err := maps.Get(ctx, refs.ConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	delete(cm.Labels, LabelFramework)
	if _, err := maps.Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if result, err := c.ReconcileConfig(ctx, spec); err != nil || !result.ConfigMapChanged || patches != 4 {
		t.Fatalf("label repair: result=%+v patches=%d err=%v", result, patches, err)
	}
}
