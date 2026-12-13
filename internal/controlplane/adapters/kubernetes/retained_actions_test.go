package k8s

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestRetainedReconcileActions(t *testing.T) {
	for _, tc := range []struct {
		name        string
		withOMP     bool
		configReads []int
		resumeReads []int
	}{
		{"codex", false, []int{8, 3}, []int{10, 9, 5}},
		{"codex-and-omp", true, []int{10, 4}, []int{12, 11, 6}},
	} {
		t.Run(tc.name+"/config", func(t *testing.T) {
			ctx := context.Background()
			c, cs, spec, refs := retainedActionWorker(t, tc.withOMP)
			spec.ExistingRefs = &refs
			spec.Config.DesiredConfigJSON = `{"revision":2}`
			maps := cs.CoreV1().ConfigMaps(spec.Namespace)
			cm, err := maps.Get(ctx, refs.ConfigMap, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			cm.ResourceVersion = "42"
			if _, err := maps.Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			cs.ClearActions()
			result, err := c.ReconcileConfig(ctx, spec)
			if err != nil || !result.Changed || !result.ConfigMapChanged {
				t.Fatalf("changed config = %+v, %v", result, err)
			}
			actions := cs.Actions()
			if !actions[len(actions)-1].Matches("list", "pods") {
				t.Fatal("missing projection lookup")
			}
			assertRetainedActions(t, actions[:len(actions)-1], tc.configReads, []string{"update configmaps/" + refs.ConfigMap})
			for _, action := range actions {
				if update, ok := action.(k8stesting.UpdateAction); ok {
					updated := update.GetObject().(*corev1.ConfigMap)
					if updated.ResourceVersion != cm.ResourceVersion {
						t.Fatalf("ConfigMap update resourceVersion = %q, want %q", updated.ResourceVersion, cm.ResourceVersion)
					}
				}
			}
			cs.ClearActions()
			result, err = c.ReconcileConfig(ctx, spec)
			if err != nil || result.Changed || result.ConfigMapChanged {
				t.Fatalf("unchanged config = %+v, %v", result, err)
			}
			assertRetainedActions(t, cs.Actions(), tc.configReads[:1], nil)
		})
		t.Run(tc.name+"/resume", func(t *testing.T) {
			c, cs, spec, refs := retainedActionWorker(t, tc.withOMP)
			if _, err := c.Resume(context.Background(), spec, refs); err != nil {
				t.Fatal(err)
			}
			assertRetainedActions(t, cs.Actions(), tc.resumeReads, []string{
				"create secrets/" + refs.Secret, "update deployments/" + refs.Deployment,
			})
		})
	}
}

func TestRetainedConfigRejectsChangedObjectsAtWriteBoundary(t *testing.T) {
	for _, race := range []string{"configmap-conflict", "pvc-lost", "pvc-foreign"} {
		t.Run(race, func(t *testing.T) {
			c, cs, spec, refs := retainedActionWorker(t, false)
			spec.ExistingRefs = &refs
			spec.Config.DesiredConfigJSON = `{"revision":2}`
			cv := schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
			name := refs.VolumeClaims["workspace"]
			writes := 0
			cs.PrependReactor("update", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
				writes++
				switch race {
				case "configmap-conflict":
					return true, nil, apierrors.NewConflict(action.GetResource().GroupResource(), refs.ConfigMap, errors.New("resource version changed"))
				case "pvc-lost":
					if err := cs.Tracker().Delete(cv, spec.Namespace, name); err != nil {
						t.Fatal(err)
					}
				case "pvc-foreign":
					obj, err := cs.Tracker().Get(cv, spec.Namespace, name)
					if err != nil {
						t.Fatal(err)
					}
					pvc := obj.(*corev1.PersistentVolumeClaim)
					pvc.Labels[LabelContainerID] = "other"
					if err := cs.Tracker().Update(cv, pvc, spec.Namespace); err != nil {
						t.Fatal(err)
					}
				}
				return false, nil, nil
			})
			result, err := c.ReconcileConfig(context.Background(), spec)
			switch race {
			case "configmap-conflict":
				if !apierrors.IsConflict(err) || result.ConfigMapChanged {
					t.Fatalf("want update conflict, got %+v, %v", result, err)
				}
			case "pvc-lost":
				if !errors.Is(err, environment.ErrObjectNotFound) || !result.ConfigMapChanged {
					t.Fatalf("want lost PVC error after update, got %+v, %v", result, err)
				}
			case "pvc-foreign":
				if !errors.Is(err, environment.ErrConflict) || !result.ConfigMapChanged {
					t.Fatalf("want PVC ownership error after update, got %+v, %v", result, err)
				}
			}
			if writes != 1 {
				t.Fatalf("got %d ConfigMap updates, want one", writes)
			}
			for _, a := range cs.Actions() {
				if a.GetVerb() != "get" && !a.Matches("update", "configmaps") {
					t.Fatalf("unexpected write: %s %s", a.GetVerb(), a.GetResource().Resource)
				}
			}
		})
	}
}

func retainedActionWorker(t *testing.T, withOMP bool) (*Client, *fake.Clientset, environment.WorkerSpec, environment.ObjectRefs) {
	t.Helper()
	if !withOMP {
		return retainedWorker(t, false)
	}
	ctx := context.Background()
	c, cs := newFakeOperator(t)
	spec := bothAgentSpec()
	config, models := "{}\n", []byte("providers: {}\n")
	spec.OMP = &environment.OMPProjection{
		ConfigYAML: config, ConfigSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(config))),
		ModelsSHA256: fmt.Sprintf("%x", sha256.Sum256(models)),
	}
	secrets, err := NewOMPSecrets(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := secrets.EnsureInstanceModels(ctx, spec.ContainerID, models); err != nil {
		t.Fatal(err)
	}
	refs, err := c.Provision(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Scale(ctx, refs, 0); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteIPCToken(ctx, spec.ContainerID); err != nil {
		t.Fatal(err)
	}
	cs.ClearActions()
	return c, cs, spec, refs
}

func assertRetainedActions(t *testing.T, actions []k8stesting.Action, wantReads []int, wantWrites []string) {
	t.Helper()
	reads := []int{0}
	var writes, sequence []string
	for _, a := range actions {
		action := a.GetVerb() + " " + a.GetResource().Resource
		switch a := a.(type) {
		case k8stesting.GetAction:
			action += "/" + a.GetName()
			reads[len(reads)-1]++
		case k8stesting.CreateAction:
			action += "/" + a.GetObject().(metav1.Object).GetName()
		case k8stesting.UpdateAction:
			action += "/" + a.GetObject().(metav1.Object).GetName()
		}
		sequence = append(sequence, action)
		if a.GetVerb() != "get" {
			writes = append(writes, action)
			reads = append(reads, 0)
		}
	}
	if !slices.Equal(reads, wantReads) || !slices.Equal(writes, wantWrites) {
		t.Errorf("GETs between writes = %v, writes = %v; want %v, %v", reads, writes, wantReads, wantWrites)
	}
	t.Logf("GETs between writes = %v, actions = %v", reads, sequence)
}
