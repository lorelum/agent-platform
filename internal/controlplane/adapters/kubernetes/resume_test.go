package k8s

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"reflect"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func retainedWorker(t *testing.T, adopted bool) (*Client, *fake.Clientset, environment.WorkerSpec, environment.ObjectRefs) {
	t.Helper()
	c, cs := newFakeOperator(t)
	spec := testSpec()
	if adopted {
		spec.Name = "display-name-not-container-id"
		spec.ExistingRefs = &environment.ObjectRefs{Namespace: spec.Namespace, ContainerID: spec.ContainerID,
			Deployment: "old-worker", Service: "old-endpoint", ConfigMap: "old-settings",
			PVCs: []string{"saved-project", "saved-codex", "saved-paseo"}, Secret: environment.IPCSecretName(spec.ContainerID)}
		spec.ExistingRefs.VolumeClaims = map[string]string{"workspace": "saved-project", "codex-home": "saved-codex", "paseo-home": "saved-paseo"}
		spec.ExistingRefs.IdentitySecret = environment.PaseoIdentitySecretName(spec.ContainerID)
		var random [32]byte
		if _, err := rand.Read(random[:]); err != nil {
			t.Fatal(err)
		}
		immutable := true
		if _, err := cs.CoreV1().Secrets(spec.Namespace).Create(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: passwordSecretName(spec.ContainerID), Labels: platformLabels(spec)}, Immutable: &immutable, Data: map[string][]byte{"password": []byte(base64.RawURLEncoding.EncodeToString(random[:]))}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	refs, err := c.Provision(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Scale(context.Background(), refs, 0); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteIPCToken(context.Background(), spec.ContainerID); err != nil {
		t.Fatal(err)
	}
	cs.ClearActions()
	return c, cs, spec, refs
}

func assertNoRetainedWrites(t *testing.T, cs *fake.Clientset) {
	t.Helper()
	for _, a := range cs.Actions() {
		if a.GetVerb() != "get" && a.GetVerb() != "list" {
			t.Fatalf("unexpected write before validation: %s %s", a.GetVerb(), a.GetResource().Resource)
		}
	}
}

func TestResidentUpdateAcceptsRepairableFrameworkLabelDrift(t *testing.T) {
	c, cs, spec, refs := retainedWorker(t, true)
	spec.ExistingRefs = &refs
	deployments := cs.AppsV1().Deployments(spec.Namespace)
	dep, err := deployments.Get(t.Context(), refs.Deployment, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	delete(dep.Labels, LabelFramework)
	if _, err := deployments.Update(t.Context(), dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	claims := cs.CoreV1().PersistentVolumeClaims(spec.Namespace)
	pvc, err := claims.Get(t.Context(), refs.VolumeClaims["workspace"], metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	delete(pvc.Labels, LabelFramework)
	if _, err := claims.Update(t.Context(), pvc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	cs.ClearActions()
	if err := c.VerifyResidentResources(t.Context(), spec); err != nil {
		t.Fatalf("missing framework label blocked update: %v", err)
	}
	assertNoRetainedWrites(t, cs)
}

func TestResidentUpdateRequiresOriginalVolumesAndIdentity(t *testing.T) {
	for _, resource := range []string{"persistentvolumeclaims", "secrets"} {
		t.Run(resource, func(t *testing.T) {
			c, cs, spec, refs := retainedWorker(t, true)
			spec.ExistingRefs = &refs
			if err := c.VerifyResidentResources(t.Context(), spec); err != nil {
				t.Fatal(err)
			}
			name := refs.IdentitySecret
			if resource == "persistentvolumeclaims" {
				name = refs.VolumeClaims["workspace"]
			}
			if err := cs.Tracker().Delete(schema.GroupVersionResource{Version: "v1", Resource: resource}, spec.Namespace, name); err != nil {
				t.Fatal(err)
			}
			if err := c.VerifyResidentResources(t.Context(), spec); !errors.Is(err, environment.ErrObjectNotFound) {
				t.Fatalf("missing %s admitted: %v", resource, err)
			}
			assertNoRetainedWrites(t, cs)
		})
	}
}

func TestResumeMissingRetainedObjectsNeverWrites(t *testing.T) {
	for _, adopted := range []bool{false, true} {
		for _, target := range []struct {
			resource string
			index    int
		}{
			{"services", 0}, {"configmaps", 0},
			{"persistentvolumeclaims", 0}, {"persistentvolumeclaims", 1}, {"persistentvolumeclaims", 2},
		} {
			t.Run(target.resource+string(rune('0'+target.index))+map[bool]string{true: "-adopted", false: "-provisioned"}[adopted], func(t *testing.T) {
				c, cs, spec, refs := retainedWorker(t, adopted)
				names := map[string]string{"deployments": refs.Deployment, "services": refs.Service, "configmaps": refs.ConfigMap, "persistentvolumeclaims": refs.PVCs[target.index]}
				group := ""
				if target.resource == "deployments" {
					group = "apps"
				}
				if err := cs.Tracker().Delete(schema.GroupVersionResource{Group: group, Version: "v1", Resource: target.resource}, spec.Namespace, names[target.resource]); err != nil {
					t.Fatal(err)
				}
				_, err := c.Resume(context.Background(), spec, refs)
				if !errors.Is(err, environment.ErrObjectNotFound) {
					t.Fatalf("want environment.ErrObjectNotFound, got %v", err)
				}
				assertNoRetainedWrites(t, cs)
			})
		}
	}
}

func TestResumeRejectsOwnershipBeforeWrites(t *testing.T) {
	for _, what := range []string{"deployment", "service", "configmap", "pvc0", "pvc1", "pvc2", "secret"} {
		t.Run(what, func(t *testing.T) {
			c, cs, spec, refs := retainedWorker(t, true)
			ctx := context.Background()
			labels := map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: "someone-else", LabelWorker: refs.Deployment}
			switch what {
			case "deployment":
				obj, _ := cs.AppsV1().Deployments(spec.Namespace).Get(ctx, refs.Deployment, metav1.GetOptions{})
				obj.Labels = labels
				_, _ = cs.AppsV1().Deployments(spec.Namespace).Update(ctx, obj, metav1.UpdateOptions{})
			case "service":
				obj, _ := cs.CoreV1().Services(spec.Namespace).Get(ctx, refs.Service, metav1.GetOptions{})
				obj.Labels = labels
				_, _ = cs.CoreV1().Services(spec.Namespace).Update(ctx, obj, metav1.UpdateOptions{})
			case "configmap":
				obj, _ := cs.CoreV1().ConfigMaps(spec.Namespace).Get(ctx, refs.ConfigMap, metav1.GetOptions{})
				obj.Labels = labels
				_, _ = cs.CoreV1().ConfigMaps(spec.Namespace).Update(ctx, obj, metav1.UpdateOptions{})
			case "secret":
				_, _ = cs.CoreV1().Secrets(spec.Namespace).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: refs.Secret, Labels: labels}, Data: map[string][]byte{IPCSecretKey: []byte("not-owned")}}, metav1.CreateOptions{})
			default:
				i := int(what[3] - '0')
				obj, _ := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Get(ctx, refs.PVCs[i], metav1.GetOptions{})
				obj.Labels = labels
				_, _ = cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Update(ctx, obj, metav1.UpdateOptions{})
			}
			cs.ClearActions()
			_, err := c.Resume(ctx, spec, refs)
			if !errors.Is(err, environment.ErrConflict) {
				t.Fatalf("want environment.ErrConflict, got %v", err)
			}
			assertNoRetainedWrites(t, cs)
		})
	}
}

func TestResumeRetainsAdoptedNamesAndDataTopology(t *testing.T) {
	c, cs, spec, refs := retainedWorker(t, true)
	ctx := context.Background()
	dep, _ := cs.AppsV1().Deployments(spec.Namespace).Get(ctx, refs.Deployment, metav1.GetOptions{})
	dep.Spec.Template.Spec.Volumes = append(dep.Spec.Template.Spec.Volumes, corev1.Volume{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	dep.Spec.Template.Spec.Containers[0].VolumeMounts = append(dep.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "scratch", MountPath: "/scratch"})
	dep.Spec.Template.Annotations = map[string]string{"operator-note": "keep"}
	_, _ = cs.AppsV1().Deployments(spec.Namespace).Update(ctx, dep, metav1.UpdateOptions{})
	beforePVCs := make([]corev1.PersistentVolumeClaim, 3)
	for i, name := range refs.PVCs {
		p, _ := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Get(ctx, name, metav1.GetOptions{})
		// An adopted claim need not match fresh-provisioning size/defaults.
		p.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("100Gi")
		p.Spec.VolumeName = "retained-volume-" + name
		p, _ = cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Update(ctx, p, metav1.UpdateOptions{})
		beforePVCs[i] = *p
	}
	svc, _ := cs.CoreV1().Services(spec.Namespace).Get(ctx, refs.Service, metav1.GetOptions{})
	svc.Spec.ClusterIP = "10.0.0.80"
	_, _ = cs.CoreV1().Services(spec.Namespace).Update(ctx, svc, metav1.UpdateOptions{})
	originalRefs := refs
	originalRefs.PVCs = append([]string(nil), refs.PVCs...)
	// The resume API accepts persisted PVC lists in any order.
	refs.PVCs = []string{originalRefs.PVCs[2], originalRefs.PVCs[0], originalRefs.PVCs[1]}
	spec.Image.Tag = "baseline-v3.0"
	spec.Config.DesiredConfigJSON = `{"revision":2}`
	spec.Replicas = int32Ptr(0)
	cs.ClearActions()
	got, err := c.Resume(ctx, spec, refs)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, refs) {
		t.Fatalf("saved refs changed: got %+v want %+v", got, refs)
	}
	for _, a := range cs.Actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource != "secrets" {
			t.Fatalf("unexpected create: %v", a)
		}
		if a.GetResource().Resource == "persistentvolumeclaims" && a.GetVerb() != "get" {
			t.Fatalf("PVC mutated: %v", a)
		}
	}
	restored, _ := cs.AppsV1().Deployments(spec.Namespace).Get(ctx, refs.Deployment, metav1.GetOptions{})
	if *restored.Spec.Replicas != 1 || restored.Spec.Template.Spec.Containers[0].Image != spec.Image.Repository+":"+spec.Image.Tag {
		t.Fatalf("not restored: %+v", restored.Spec)
	}
	if !reflect.DeepEqual(restored.Spec.Template.Spec.Volumes, dep.Spec.Template.Spec.Volumes) || !reflect.DeepEqual(restored.Spec.Template.Spec.Containers[0].VolumeMounts, dep.Spec.Template.Spec.Containers[0].VolumeMounts) {
		t.Fatal("data topology rewritten")
	}
	if restored.Spec.Template.Annotations["operator-note"] != "keep" {
		t.Fatal("annotation lost")
	}
	for i, name := range originalRefs.PVCs {
		p, _ := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Get(ctx, name, metav1.GetOptions{})
		if !reflect.DeepEqual(*p, beforePVCs[i]) {
			t.Fatalf("PVC %s changed", name)
		}
	}
	svc, _ = cs.CoreV1().Services(spec.Namespace).Get(ctx, refs.Service, metav1.GetOptions{})
	if svc.Spec.ClusterIP != "10.0.0.80" {
		t.Fatal("ClusterIP changed")
	}
	cm, _ := cs.CoreV1().ConfigMaps(spec.Namespace).Get(ctx, refs.ConfigMap, metav1.GetOptions{})
	if cm.Data[CMKeyDesiredConfigJSON] != spec.Config.DesiredConfigJSON {
		t.Fatal("config not reconciled")
	}
	token, err := c.GetIPCToken(ctx, spec.ContainerID)
	if err != nil {
		t.Fatal(err)
	}
	cs.ClearActions()
	if _, err := c.Resume(ctx, spec, refs); err != nil {
		t.Fatal(err)
	}
	assertNoRetainedWrites(t, cs)
	tokenAgain, _ := c.GetIPCToken(ctx, spec.ContainerID)
	if token != tokenAgain {
		t.Fatal("existing IPC token rotated")
	}
	// Parent's ordinary reconciliation must also target the saved names.
	spec.ExistingRefs = &refs
	spec.Replicas = int32Ptr(1)
	spec.Image.Tag = "baseline-v3.1"
	result, err := c.Reconcile(ctx, spec)
	if err != nil || result.Refs.Deployment != refs.Deployment || result.Refs.ContainerID != spec.ContainerID {
		t.Fatalf("reconcile actual refs: %+v %v", result, err)
	}
}

func TestResumeLostPVCAfterValidationNeverCreatesIt(t *testing.T) {
	c, cs, spec, refs := retainedWorker(t, false)
	removed := false
	cs.PrependReactor("create", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		removed = true
		err := cs.Tracker().Delete(schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}, spec.Namespace, refs.PVCs[2])
		return false, nil, err
	})
	_, err := c.Resume(context.Background(), spec, refs)
	if !removed || !errors.Is(err, environment.ErrObjectNotFound) {
		t.Fatalf("race not detected: %v", err)
	}
	for _, a := range cs.Actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource != "secrets" {
			t.Fatalf("data recreated after disappearance: %v", a)
		}
		if a.GetVerb() == "update" {
			t.Fatalf("updated before repeated preflight completed: %v", a)
		}
	}
}

func TestResumeIdentityDriftBeforeWrites(t *testing.T) {
	for _, what := range []string{"namespace", "container-id", "pvc-ref", "cm-ref", "secret-ref", "selector", "container"} {
		t.Run(what, func(t *testing.T) {
			c, cs, spec, refs := retainedWorker(t, true)
			expected := environment.ErrSpecDrift
			dep, _ := cs.AppsV1().Deployments(spec.Namespace).Get(context.Background(), refs.Deployment, metav1.GetOptions{})
			switch what {
			case "namespace":
				refs.Namespace = "other"
				expected = environment.ErrSpecDrift
			case "container-id":
				refs.ContainerID = "other"
				expected = environment.ErrSpecDrift
			case "pvc-ref", "cm-ref", "secret-ref":
				for i := range dep.Spec.Template.Spec.Volumes {
					volume := &dep.Spec.Template.Spec.Volumes[i]
					if what == "pvc-ref" && volume.Name == "workspace" {
						volume.PersistentVolumeClaim.ClaimName = "other"
					}
					if what == "cm-ref" && volume.ConfigMap != nil {
						volume.ConfigMap.Name = "other"
					}
					if what == "secret-ref" && volume.Name == "ipc-token" {
						volume.Secret.SecretName = "other"
					}
				}
			case "selector":
				dep.Spec.Selector.MatchLabels[LabelWorker] = "other"
			case "container":
				dep.Spec.Template.Spec.Containers[0].Name = "other"
			}
			_, _ = cs.AppsV1().Deployments(spec.Namespace).Update(context.Background(), dep, metav1.UpdateOptions{})
			cs.ClearActions()
			_, err := c.Resume(context.Background(), spec, refs)
			if !errors.Is(err, expected) {
				t.Fatalf("want %v, got %v", expected, err)
			}
			assertNoRetainedWrites(t, cs)
		})
	}
}

var _ environment.WorkerOperator = (*Client)(nil)

func TestResumeRejectsInvalidSavedRefsBeforeWrites(t *testing.T) {
	for _, what := range []string{"deployment", "service", "configmap", "pvc-empty", "pvc-invalid", "pvc-duplicate", "pvc-count", "secret"} {
		t.Run(what, func(t *testing.T) {
			c, cs, spec, refs := retainedWorker(t, true)
			switch what {
			case "deployment":
				refs.Deployment = ""
			case "service":
				refs.Service = "INVALID/NAME"
			case "configmap":
				refs.ConfigMap = ".."
			case "pvc-empty":
				refs.VolumeClaims["workspace"] = ""
			case "pvc-invalid":
				refs.VolumeClaims["codex-home"] = "INVALID/NAME"
			case "pvc-duplicate":
				refs.VolumeClaims["paseo-home"] = refs.VolumeClaims["workspace"]
			case "pvc-count":
				delete(refs.VolumeClaims, "workspace")
			case "secret":
				refs.Secret = "old-worker-ipc"
			}
			_, err := c.Resume(context.Background(), spec, refs)
			if !errors.Is(err, environment.ErrSpecDrift) {
				t.Fatalf("want environment.ErrSpecDrift, got %v", err)
			}
			assertNoRetainedWrites(t, cs)
			if len(cs.Actions()) != 0 {
				t.Fatalf("invalid refs should be rejected before API calls: %v", cs.Actions())
			}
		})
	}
}

func TestResumePVCLostDuringReconcileIsNeverRecreated(t *testing.T) {
	c, cs, spec, refs := retainedWorker(t, false)
	removed := false
	cs.PrependReactor("update", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
		removed = true
		err := cs.Tracker().Delete(schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}, spec.Namespace, refs.PVCs[1])
		return false, nil, err
	})
	_, err := c.Resume(context.Background(), spec, refs)
	if !removed || !errors.Is(err, environment.ErrObjectNotFound) {
		t.Fatalf("late disappearance not reported: %v", err)
	}
	for _, a := range cs.Actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource != "secrets" {
			t.Fatalf("data recreated after validation: %v", a)
		}
	}
}

func TestRenderWorkerExistingRefs(t *testing.T) {
	spec := testSpec()
	refs := environment.ObjectRefs{Namespace: spec.Namespace, ContainerID: spec.ContainerID,
		Deployment: "retained-deployment", Service: "retained-service", ConfigMap: "retained-settings",
		PVCs: []string{"retained-workspace", "retained-codex", "retained-paseo"}, Secret: environment.IPCSecretName(spec.ContainerID)}
	refs.VolumeClaims = map[string]string{"workspace": "retained-workspace", "codex-home": "retained-codex", "paseo-home": "retained-paseo"}
	refs.IdentitySecret = environment.PaseoIdentitySecretName(spec.ContainerID)
	spec.ExistingRefs = &refs
	bundle, err := renderWorker(spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := bundle.refs(spec.Namespace); !reflect.DeepEqual(got, refs) {
		t.Fatalf("rendered names/ownership differ: %+v", got)
	}
	if bundle.Deployment.Labels[LabelContainerID] != spec.ContainerID || bundle.Deployment.Labels[LabelWorker] != refs.Deployment || bundle.Deployment.Spec.Template.Labels[LabelWorker] != refs.Deployment || bundle.Service.Spec.Selector[LabelWorker] != refs.Deployment {
		t.Fatal("object ID and worker identity conflated")
	}
	volumes := bundle.Deployment.Spec.Template.Spec.Volumes
	for _, volume := range volumes {
		if volume.PersistentVolumeClaim != nil && volume.PersistentVolumeClaim.ClaimName != refs.VolumeClaims[volume.Name] {
			t.Fatalf("volume role %s not using saved PVC", volume.Name)
		}
		if volume.ConfigMap != nil && volume.ConfigMap.Name != refs.ConfigMap {
			t.Fatal("saved ConfigMap not projected")
		}
	}
}

func TestResumeRechecksIdentityAfterTokenRecovery(t *testing.T) {
	c, cs, spec, refs := retainedWorker(t, false)
	cs.PrependReactor("create", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.(k8stesting.CreateAction).GetObject().(*corev1.Secret).Name != environment.IPCSecretName(spec.ContainerID) {
			return false, nil, nil
		}
		resource := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
		obj, err := cs.Tracker().Get(resource, spec.Namespace, refs.Deployment)
		if err != nil {
			t.Fatal(err)
		}
		dep := obj.(*appsv1.Deployment).DeepCopy()
		dep.Spec.Template.Spec.Containers[0].VolumeMounts = nil
		if err := cs.Tracker().Update(resource, dep, spec.Namespace); err != nil {
			t.Fatal(err)
		}
		return false, nil, nil
	})
	if _, err := c.Resume(context.Background(), spec, refs); !errors.Is(err, environment.ErrSpecDrift) {
		t.Fatalf("identity drift after token recovery must fail: %v", err)
	}
	for _, action := range cs.Actions() {
		if action.GetResource().Resource == "deployments" && action.GetVerb() != "get" {
			t.Fatal("deployment mutated after identity drift")
		}
	}
}
