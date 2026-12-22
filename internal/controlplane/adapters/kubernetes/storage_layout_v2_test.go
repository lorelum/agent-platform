package k8s

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	storage "github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/native/paseo"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func configureFakeBridgeClient(t *testing.T) (*Client, *fake.Clientset) {
	t.Helper()
	ctx := context.Background()
	c, cs := newFakeOperator(t)
	workerCA := makeBridgeCertificate(t, "worker-root", nil)
	centralCA := makeBridgeCertificate(t, "client-root", nil)
	probe := makeBridgeCertificate(t, "probe", &centralCA)
	for name, data := range map[string]map[string][]byte{
		"bridge-worker-ca": {corev1.TLSCertKey: workerCA.certPEM, corev1.TLSPrivateKeyKey: workerCA.keyPEM},
		"bridge-cp-probe":  {corev1.TLSCertKey: probe.certPEM, corev1.TLSPrivateKeyKey: probe.keyPEM, "ca.crt": centralCA.certPEM},
	} {
		if _, err := cs.CoreV1().Secrets("agents").Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name}, Data: data}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.ConfigureWorkerBridge(ctx, WorkerBridgeTLSRefs{WorkerCASecret: "bridge-worker-ca", ProbeSecret: "bridge-cp-probe"}); err != nil {
		t.Fatal(err)
	}
	return c, cs
}

func residentFixtureSpec(t *testing.T, c *Client, id, selection string, bridge, v2, custom bool) environment.WorkerSpec {
	t.Helper()
	spec := testSpec()
	if selection != "codex" {
		spec = bothAgentSpec()
	}
	spec.ContainerID, spec.Name = id, "worker-"+id
	spec.SecretRefs = []environment.SecretRef{{EnvVar: "PASEO_PASSWORD", SecretName: passwordSecretName(id), Key: "password"}}
	spec.CustomEnabled = custom
	if v2 {
		spec.WorkerContent = true
		spec.StorageLayoutVersion = environment.StorageLayoutV2
	}
	if bridge {
		spec.Bridge = &environment.BridgeWorker{
			WorkerURL:           "wss://paseo-central.agents.svc:6767/ws",
			WorkerHost:          id + ".example.test",
			WorkerTLSServerName: "paseo-workerops.example.test",
		}
	}
	if selection == "omp" {
		delete(spec.AgentImages, "codex")
		spec.Framework = "omp"
	}
	if selection != "codex" {
		models := []byte("providers: {}\n")
		spec.OMP.ModelsSHA256 = fmt.Sprintf("%x", sha256.Sum256(models))
		secrets, err := NewOMPSecrets(c)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := secrets.EnsureInstanceModels(context.Background(), id, models); err != nil {
			t.Fatal(err)
		}
	}
	return spec
}

func verifySpecFromRefs(spec environment.WorkerSpec, refs environment.ObjectRefs) environment.WorkerSpec {
	return environment.WorkerSpec{
		ContainerID: spec.ContainerID, Framework: spec.Framework, Namespace: spec.Namespace,
		ExistingRefs: &refs, WorkerContent: spec.WorkerContent, WorkerContentPending: spec.WorkerContentPending,
		StorageLayoutVersion: refs.StorageLayoutVersion, AgentImages: spec.AgentImages,
	}
}

func TestStorageLayoutV2ProvisionPVCCountsAndIdentity(t *testing.T) {
	for _, tc := range []struct {
		selection string
		wantPVCs  int
	}{{"codex", 3}, {"omp", 3}, {"both", 4}} {
		t.Run(tc.selection, func(t *testing.T) {
			ctx := context.Background()
			c, cs := configureFakeBridgeClient(t)
			spec := residentFixtureSpec(t, c, "ctr-v2-"+tc.selection, tc.selection, true, true, false)

			refs, err := c.Provision(ctx, spec)
			if err != nil {
				t.Fatalf("Provision: %v", err)
			}
			if refs.StorageLayoutVersion != environment.StorageLayoutV2 || refs.VolumeClaims["paseo-home"] != "" || len(refs.PVCs) != tc.wantPVCs || len(refs.VolumeClaims) != tc.wantPVCs {
				t.Fatalf("unexpected v2 refs: %+v (want %d PVCs)", refs, tc.wantPVCs)
			}
			pvcs, err := cs.CoreV1().PersistentVolumeClaims("agents").List(ctx, metav1.ListOptions{})
			if err != nil || len(pvcs.Items) != tc.wantPVCs {
				t.Fatalf("cluster PVCs = %d, want %d (err=%v)", len(pvcs.Items), tc.wantPVCs, err)
			}
			dep, err := cs.AppsV1().Deployments("agents").Get(ctx, refs.Deployment, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if dep.Annotations[AnnotationStorageLayoutVersion] != environment.StorageLayoutV2 {
				t.Fatalf("Deployment annotation = %q, want %q", dep.Annotations[AnnotationStorageLayoutVersion], environment.StorageLayoutV2)
			}
			if _, inTemplate := dep.Spec.Template.Annotations[AnnotationStorageLayoutVersion]; inTemplate {
				t.Fatalf("storage layout annotation leaked into PodTemplate: %+v", dep.Spec.Template.Annotations)
			}
			if v := volumeByName(dep.Spec.Template.Spec.Volumes, "paseo-home"); v == nil || v.EmptyDir == nil || v.PersistentVolumeClaim != nil {
				t.Fatalf("paseo-home volume must be emptyDir: %+v", v)
			}
			if err := validatePaseoIdentityMount(dep, spec.ContainerID); err != nil {
				t.Fatalf("v2 identity mount invalid: %v", err)
			}
			if serverID, err := c.ReadPaseoServerID(ctx, spec.ContainerID); err != nil || serverID == "" {
				t.Fatalf("ReadPaseoServerID: %q %v", serverID, err)
			}
		})
	}

	c, _ := configureFakeBridgeClient(t)
	noBridge := testSpec()
	noBridge.StorageLayoutVersion = environment.StorageLayoutV2
	if _, err := c.Provision(context.Background(), noBridge); !errors.Is(err, environment.ErrInvalidSpec) {
		t.Fatalf("v2 without bridge accepted: %v", err)
	}
	unknown := testSpec()
	unknown.StorageLayoutVersion = "9"
	if _, err := c.Provision(context.Background(), unknown); !errors.Is(err, environment.ErrSpecDrift) {
		t.Fatalf("unknown layout version accepted: %v", err)
	}
}

func TestLegacyBridgeAndNonBridgeAvoidPodReplacementAndKeepSecurityRepair(t *testing.T) {
	for _, tc := range []struct {
		name, selection string
		bridge, custom  bool
	}{
		{"codex-non-bridge", "codex", false, false},
		{"omp-custom-bridge", "omp", true, true},
		{"both-bridge", "both", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c, cs := configureFakeBridgeClient(t)
			spec := residentFixtureSpec(t, c, "ctr-old-"+tc.name, tc.selection, tc.bridge, false, tc.custom)

			refs, err := c.Provision(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			spec.ExistingRefs = &refs
			origServerID, err := c.ReadPaseoServerID(ctx, spec.ContainerID)
			if err != nil {
				t.Fatal(err)
			}

			// Normal Reconcile: zero writes, no Pod replacement, no v2 annotation.
			cs.ClearActions()
			if res, err := c.Reconcile(ctx, spec); err != nil || res.Changed {
				t.Fatalf("legacy reconcile changed=%v err=%v", res.Changed, err)
			}
			assertNoRetainedWrites(t, cs)

			// Security projection repair keeps legacy paseo-home PVC.
			dep, _ := cs.AppsV1().Deployments("agents").Get(ctx, refs.Deployment, metav1.GetOptions{})
			if _, hasAnno := dep.Annotations[AnnotationStorageLayoutVersion]; hasAnno {
				t.Fatalf("legacy deployment gained v2 annotation: %+v", dep.Annotations)
			}
			dep.Spec.Template.Spec.AutomountServiceAccountToken = nil
			_, _ = cs.AppsV1().Deployments("agents").Update(ctx, dep, metav1.UpdateOptions{})
			if res, err := c.Reconcile(ctx, spec); err != nil || !res.Changed {
				t.Fatalf("security repair failed: changed=%v err=%v", res.Changed, err)
			}
			repaired, _ := cs.AppsV1().Deployments("agents").Get(ctx, refs.Deployment, metav1.GetOptions{})
			if repaired.Spec.Template.Spec.AutomountServiceAccountToken == nil || *repaired.Spec.Template.Spec.AutomountServiceAccountToken {
				t.Fatal("automountServiceAccountToken not repaired")
			}

			// Explicit update + Release/Wake retain original paseo-home PVC & server-id.
			spec.Image.Tag = "baseline-v2.99"
			for name, img := range spec.AgentImages {
				img.Tag = "baseline-v2.99"
				spec.AgentImages[name] = img
			}
			if _, err := c.Reconcile(ctx, spec); err != nil {
				t.Fatalf("legacy explicit update: %v", err)
			}
			if err := c.Scale(ctx, refs, 0); err != nil {
				t.Fatal(err)
			}
			if err := c.DeleteIPCToken(ctx, spec.ContainerID); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Resume(ctx, spec, refs); err != nil {
				t.Fatalf("legacy resume: %v", err)
			}
			if afterID, err := c.ReadPaseoServerID(ctx, spec.ContainerID); err != nil || afterID != origServerID {
				t.Fatalf("server-id drifted: %q -> %q (%v)", origServerID, afterID, err)
			}
			afterDep, _ := cs.AppsV1().Deployments("agents").Get(ctx, refs.Deployment, metav1.GetOptions{})
			if v := volumeByName(afterDep.Spec.Template.Spec.Volumes, "paseo-home"); v == nil || v.PersistentVolumeClaim == nil || v.PersistentVolumeClaim.ClaimName != refs.VolumeClaims["paseo-home"] {
				t.Fatalf("legacy wake altered paseo-home PVC: %+v", v)
			}
		})
	}
}

func TestStorageLayoutV2LifecyclePreflightRecoveryAndCleanup(t *testing.T) {
	ctx := context.Background()
	c, cs := configureFakeBridgeClient(t)
	spec := residentFixtureSpec(t, c, "ctr-v2-life", "both", true, true, false)
	refs, err := c.Provision(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	spec.ExistingRefs = &refs
	origServerID, err := c.ReadPaseoServerID(ctx, spec.ContainerID)
	if err != nil {
		t.Fatal(err)
	}
	origSecret, err := cs.CoreV1().Secrets("agents").Get(ctx, refs.IdentitySecret, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	origKeypair := append([]byte(nil), origSecret.Data[paseo.IdentityFilename]...)

	// Read-only #562 VerifyResidentResources preflight passes without writes.
	cs.ClearActions()
	if err := c.VerifyResidentResources(ctx, verifySpecFromRefs(spec, refs)); err != nil {
		t.Fatalf("VerifyResidentResources v2: %v", err)
	}
	assertNoRetainedWrites(t, cs)

	// Missing Deployment annotation on a matching v2 worker repairs metadata ONLY
	// (no PodTemplate change, no Bridge target revocation).
	target := targetForPod("pod-uid-1", spec.ContainerID+".agents.svc.cluster.local")
	if _, err := cs.CoreV1().ConfigMaps("agents").Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: bridgeTargetConfigMap, Labels: targetConfigLabels()},
		Data:       map[string]string{spec.ContainerID + ".json": bridgeTargetJSON(target)},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	dep, _ := cs.AppsV1().Deployments("agents").Get(ctx, refs.Deployment, metav1.GetOptions{})
	beforeTemplate := dep.Spec.Template.DeepCopy()
	delete(dep.Annotations, AnnotationStorageLayoutVersion)
	_, _ = cs.AppsV1().Deployments("agents").Update(ctx, dep, metav1.UpdateOptions{})
	if res, err := c.Reconcile(ctx, spec); err != nil || !res.Changed {
		t.Fatalf("metadata repair reconcile: changed=%v err=%v", res.Changed, err)
	}
	repaired, _ := cs.AppsV1().Deployments("agents").Get(ctx, refs.Deployment, metav1.GetOptions{})
	if repaired.Annotations[AnnotationStorageLayoutVersion] != environment.StorageLayoutV2 || !reflect.DeepEqual(repaired.Spec.Template, *beforeTemplate) {
		t.Fatalf("metadata repair altered PodTemplate or missed annotation: %+v", repaired.Annotations)
	}
	if published, err := c.bridgeTargetPublished(ctx, spec.ContainerID, target); err != nil || !published {
		t.Fatalf("metadata repair revoked Bridge target: published=%v err=%v", published, err)
	}

	// Release -> Wake, explicit update, missing Deployment preflight & restore preserve v2 and identity.
	if err := c.Scale(ctx, refs, 0); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteIPCToken(ctx, spec.ContainerID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Resume(ctx, spec, refs); err != nil {
		t.Fatalf("v2 Resume: %v", err)
	}
	spec.Image.Tag = "baseline-v2.99"
	for name, img := range spec.AgentImages {
		img.Tag = "baseline-v2.99"
		spec.AgentImages[name] = img
	}
	if _, err := c.Reconcile(ctx, spec); err != nil {
		t.Fatalf("v2 explicit update: %v", err)
	}
	if err := cs.AppsV1().Deployments("agents").Delete(ctx, refs.Deployment, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	cs.ClearActions()
	if err := c.VerifyResidentResources(ctx, verifySpecFromRefs(spec, refs)); err != nil {
		t.Fatalf("VerifyResidentResources v2 without Deployment: %v", err)
	}
	assertNoRetainedWrites(t, cs)
	if _, err := c.Resume(ctx, spec, refs); err != nil {
		t.Fatalf("v2 missing deployment restore: %v", err)
	}
	restored, _ := cs.AppsV1().Deployments("agents").Get(ctx, refs.Deployment, metav1.GetOptions{})
	if restored.Annotations[AnnotationStorageLayoutVersion] != environment.StorageLayoutV2 || volumeByName(restored.Spec.Template.Spec.Volumes, "paseo-home").EmptyDir == nil {
		t.Fatalf("restored deployment lost v2 layout")
	}
	if _, err := cs.CoreV1().PersistentVolumeClaims("agents").Get(ctx, spec.ContainerID+"-paseo", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("v2 recovery created paseo-home PVC: %v", err)
	}
	if afterID, err := c.ReadPaseoServerID(ctx, spec.ContainerID); err != nil || afterID != origServerID {
		t.Fatalf("v2 server-id changed: %q -> %q (%v)", origServerID, afterID, err)
	}
	if afterSec, err := cs.CoreV1().Secrets("agents").Get(ctx, refs.IdentitySecret, metav1.GetOptions{}); err != nil || !bytes.Equal(afterSec.Data[paseo.IdentityFilename], origKeypair) {
		t.Fatalf("v2 identity Secret changed: %v", err)
	}

	// Orphan discovery & Purge touch only owned verified v2 resources (foreign PVC untouched).
	foreignPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:   spec.ContainerID + "-paseo",
			Labels: map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: "other-worker", LabelWorker: "other-worker"},
		},
	}
	if _, err := cs.CoreV1().PersistentVolumeClaims("agents").Create(ctx, foreignPVC, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	managed, err := c.ListManaged(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var foundV2 *environment.ObjectRefs
	for i := range managed {
		if managed[i].ContainerID == spec.ContainerID {
			foundV2 = &managed[i]
		}
	}
	if foundV2 == nil || len(foundV2.PVCs) != 4 {
		t.Fatalf("ListManaged v2 PVCs = %+v, want 4", foundV2)
	}
	if changed, err := c.MarkOrphan(ctx, *foundV2); err != nil || !changed {
		t.Fatalf("MarkOrphan v2: changed=%v err=%v", changed, err)
	}
	if err := c.DeleteWithPVCs(ctx, refs); err != nil {
		t.Fatalf("DeleteWithPVCs v2: %v", err)
	}
	if _, err := cs.CoreV1().PersistentVolumeClaims("agents").Get(ctx, foreignPVC.Name, metav1.GetOptions{}); err != nil {
		t.Fatalf("v2 Purge deleted unrelated PVC: %v", err)
	}
	for _, claim := range refs.VolumeClaims {
		if _, err := cs.CoreV1().PersistentVolumeClaims("agents").Get(ctx, claim, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("v2 Purge left PVC %s behind: %v", claim, err)
		}
	}
}

func TestStorageLayoutContradictionsFailClosedWithoutWrites(t *testing.T) {
	assertAllPathsReject := func(t *testing.T, c *Client, cs *fake.Clientset, spec environment.WorkerSpec, refs environment.ObjectRefs, label string) {
		t.Helper()
		for _, op := range []struct {
			name string
			run  func() error
		}{
			{"Reconcile", func() error { _, err := c.Reconcile(context.Background(), spec); return err }},
			{"ReconcileConfig", func() error { _, err := c.ReconcileConfig(context.Background(), spec); return err }},
			{"Resume", func() error { _, err := c.Resume(context.Background(), spec, refs); return err }},
			{"VerifyResidentResources", func() error { return c.VerifyResidentResources(context.Background(), verifySpecFromRefs(spec, refs)) }},
		} {
			cs.ClearActions()
			if err := op.run(); err == nil {
				t.Fatalf("%s accepted %s", op.name, label)
			}
			assertNoRetainedWrites(t, cs)
		}
	}

	for _, tc := range []struct {
		name   string
		v2     bool
		mutate func(cs *fake.Clientset, dep *appsv1.Deployment, refs environment.ObjectRefs, id string)
	}{
		{"legacy-v2-annotation", false, func(_ *fake.Clientset, dep *appsv1.Deployment, _ environment.ObjectRefs, _ string) {
			dep.Annotations[AnnotationStorageLayoutVersion] = environment.StorageLayoutV2
		}},
		{"legacy-unknown-annotation", false, func(_ *fake.Clientset, dep *appsv1.Deployment, _ environment.ObjectRefs, _ string) {
			dep.Annotations[AnnotationStorageLayoutVersion] = "99"
		}},
		{"legacy-emptydir-mount", false, func(_ *fake.Clientset, dep *appsv1.Deployment, _ environment.ObjectRefs, _ string) {
			volumeByName(dep.Spec.Template.Spec.Volumes, "paseo-home").VolumeSource = corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
		}},
		{"legacy-missing-paseo-mount", false, func(_ *fake.Clientset, dep *appsv1.Deployment, _ environment.ObjectRefs, _ string) {
			mounts := dep.Spec.Template.Spec.Containers[0].VolumeMounts
			out := mounts[:0]
			for _, m := range mounts {
				if m.MountPath != "/root/.paseo" {
					out = append(out, m)
				}
			}
			dep.Spec.Template.Spec.Containers[0].VolumeMounts = out
		}},
		{"legacy-missing-paseo-pvc", false, func(cs *fake.Clientset, _ *appsv1.Deployment, refs environment.ObjectRefs, _ string) {
			_ = cs.CoreV1().PersistentVolumeClaims("agents").Delete(context.Background(), refs.VolumeClaims["paseo-home"], metav1.DeleteOptions{})
		}},
		{"v2-pvc-mount", true, func(_ *fake.Clientset, dep *appsv1.Deployment, _ environment.ObjectRefs, id string) {
			volumeByName(dep.Spec.Template.Spec.Volumes, "paseo-home").VolumeSource = corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: id + "-paseo"},
			}
		}},
		{"v2-shared-emptydir", true, func(_ *fake.Clientset, dep *appsv1.Deployment, _ environment.ObjectRefs, _ string) {
			dep.Spec.Template.Spec.Containers[0].VolumeMounts = append(dep.Spec.Template.Spec.Containers[0].VolumeMounts,
				corev1.VolumeMount{Name: "paseo-home", MountPath: "/tmp/shared-paseo"})
		}},
		{"v2-unknown-annotation", true, func(_ *fake.Clientset, dep *appsv1.Deployment, _ environment.ObjectRefs, _ string) {
			dep.Annotations[AnnotationStorageLayoutVersion] = "3"
		}},
		{"v2-missing-identity-secret", true, func(cs *fake.Clientset, _ *appsv1.Deployment, refs environment.ObjectRefs, _ string) {
			_ = cs.CoreV1().Secrets("agents").Delete(context.Background(), refs.IdentitySecret, metav1.DeleteOptions{})
		}},
		{"v2-writable-identity-mount", true, func(_ *fake.Clientset, dep *appsv1.Deployment, _ environment.ObjectRefs, _ string) {
			for i := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
				if dep.Spec.Template.Spec.Containers[0].VolumeMounts[i].Name == paseoIdentityVolume {
					dep.Spec.Template.Spec.Containers[0].VolumeMounts[i].ReadOnly = false
				}
			}
		}},
		{"v2-non-bridge-deployment", true, func(_ *fake.Clientset, dep *appsv1.Deployment, _ environment.ObjectRefs, _ string) {
			vols := dep.Spec.Template.Spec.Volumes[:0]
			for _, v := range dep.Spec.Template.Spec.Volumes {
				if v.Name != bridgeVolume {
					vols = append(vols, v)
				}
			}
			dep.Spec.Template.Spec.Volumes = vols
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var (
				c    *Client
				cs   *fake.Clientset
				spec environment.WorkerSpec
				refs environment.ObjectRefs
			)
			if tc.v2 {
				c, cs = configureFakeBridgeClient(t)
				spec = residentFixtureSpec(t, c, "ctr-v2-bad", "codex", true, true, false)
				var err error
				if refs, err = c.Provision(ctx, spec); err != nil {
					t.Fatal(err)
				}
			} else {
				c, cs, spec, refs = retainedWorker(t, false)
			}
			spec.ExistingRefs = &refs
			dep, _ := cs.AppsV1().Deployments(spec.Namespace).Get(ctx, refs.Deployment, metav1.GetOptions{})
			tc.mutate(cs, dep, refs, spec.ContainerID)
			_, _ = cs.AppsV1().Deployments(spec.Namespace).Update(ctx, dep, metav1.UpdateOptions{})
			assertAllPathsReject(t, c, cs, spec, refs, tc.name)
		})
	}
}

func TestAdoptExistingWithoutDBCoversLegacyV2AndRejections(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "adopt.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	t.Run("adopts-unmarked-legacy-and-marked-v2-bridge", func(t *testing.T) {
		c, cs := configureFakeBridgeClient(t)

		// 1. Legacy unmarked Codex worker preserving non-standard PVC names.
		legacySpec := residentFixtureSpec(t, c, "ctr-adopt-legacy", "codex", false, false, false)
		legacySpec.ExistingRefs = &environment.ObjectRefs{
			Namespace: "agents", ContainerID: legacySpec.ContainerID,
			Deployment: legacySpec.ContainerID, Service: legacySpec.ContainerID, ConfigMap: legacySpec.ContainerID + "-config",
			VolumeClaims:   map[string]string{"workspace": "custom-ws", "codex-home": "custom-codex", "paseo-home": "custom-paseo"},
			IdentitySecret: environment.PaseoIdentitySecretName(legacySpec.ContainerID),
			Secret:         environment.IPCSecretName(legacySpec.ContainerID),
		}
		var rawPass [32]byte
		if _, err := rand.Read(rawPass[:]); err != nil {
			t.Fatal(err)
		}
		immutable := true
		if _, err := cs.CoreV1().Secrets("agents").Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: passwordSecretName(legacySpec.ContainerID), Labels: platformLabels(legacySpec)},
			Immutable:  &immutable,
			Data:       map[string][]byte{"password": []byte(base64.RawURLEncoding.EncodeToString(rawPass[:]))},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Provision(ctx, legacySpec); err != nil {
			t.Fatal(err)
		}
		cs.ClearActions()
		if err := environment.AdoptExisting(ctx, store, c, c, legacySpec.ContainerID, nil); err != nil {
			t.Fatalf("AdoptExisting legacy: %v", err)
		}
		assertNoRetainedWrites(t, cs)
		gotLegacy, _ := store.GetContainer(ctx, legacySpec.ContainerID)
		var legacyRefs environment.K8sRefs
		_ = json.Unmarshal([]byte(gotLegacy.K8sRefsJSON), &legacyRefs)
		if legacyRefs.StorageLayoutVersion != "" || legacyRefs.VolumeClaims["paseo-home"] != "custom-paseo" || legacyRefs.VolumeClaims["workspace"] != "custom-ws" {
			t.Fatalf("adopted legacy refs lost original claims: %+v", legacyRefs)
		}

		// 2. Marked v2 Bridge worker (with worker-terminal=v1) adopts cleanly and matches post-adopt Reconcile/Resume.
		v2Spec := residentFixtureSpec(t, c, "ctr-adopt-v2", "codex", true, true, false)
		v2Spec.WorkerTerminalVersion = "1"
		if _, err := c.Provision(ctx, v2Spec); err != nil {
			t.Fatal(err)
		}
		cs.ClearActions()
		if err := environment.AdoptExisting(ctx, store, c, c, v2Spec.ContainerID, nil); err != nil {
			t.Fatalf("AdoptExisting v2: %v", err)
		}
		assertNoRetainedWrites(t, cs)
		gotV2, _ := store.GetContainer(ctx, v2Spec.ContainerID)
		var v2Refs environment.K8sRefs
		_ = json.Unmarshal([]byte(gotV2.K8sRefsJSON), &v2Refs)
		if v2Refs.StorageLayoutVersion != environment.StorageLayoutV2 || v2Refs.VolumeClaims["paseo-home"] != "" || len(v2Refs.VolumeClaims) != 3 ||
			v2Refs.Combination == nil || v2Refs.Combination.WorkerTerminalVersion != "1" ||
			gotV2.OwnerUserID != "" || gotV2.CatalogSnapshotJSON != "" || bytes.Contains([]byte(gotV2.K8sRefsJSON), []byte("paseo-central.agents.svc")) {
			t.Fatalf("adopted v2 registration unexpected: container=%+v refs=%+v", gotV2, v2Refs)
		}
		storedObj := environment.ObjectRefs{
			Namespace: "agents", ContainerID: v2Spec.ContainerID, Deployment: v2Refs.Deployment, Service: v2Refs.Service,
			ConfigMap: v2Refs.ConfigMap, VolumeClaims: v2Refs.VolumeClaims, IdentitySecret: v2Refs.IdentitySecret,
			Secret: v2Refs.SecretRefs[0], StorageLayoutVersion: v2Refs.StorageLayoutVersion,
		}
		v2Spec.ExistingRefs = &storedObj
		cs.ClearActions()
		if res, err := c.Reconcile(ctx, v2Spec); err != nil || res.Changed {
			t.Fatalf("post-adopt v2 Reconcile drifted: changed=%v err=%v", res.Changed, err)
		}
		assertNoRetainedWrites(t, cs)
		if _, err := c.Resume(ctx, v2Spec, storedObj); err != nil {
			t.Fatalf("post-adopt v2 Resume: %v", err)
		}
	})

	t.Run("rejects-contradictory-db-less-evidence", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			v2     bool
			mutate func(cs *fake.Clientset, dep *appsv1.Deployment, svc *corev1.Service, id string)
		}{
			{"unmarked-emptydir", true, func(_ *fake.Clientset, dep *appsv1.Deployment, _ *corev1.Service, _ string) {
				delete(dep.Annotations, AnnotationStorageLayoutVersion)
			}},
			{"v2-annotation-with-pvc", false, func(_ *fake.Clientset, dep *appsv1.Deployment, _ *corev1.Service, _ string) {
				dep.Annotations[AnnotationStorageLayoutVersion] = environment.StorageLayoutV2
			}},
			{"unknown-annotation", true, func(_ *fake.Clientset, dep *appsv1.Deployment, _ *corev1.Service, _ string) {
				dep.Annotations[AnnotationStorageLayoutVersion] = "3"
			}},
			{"v2-without-bridge-topology", false, func(_ *fake.Clientset, dep *appsv1.Deployment, _ *corev1.Service, _ string) {
				dep.Annotations[AnnotationStorageLayoutVersion] = environment.StorageLayoutV2
				volumeByName(dep.Spec.Template.Spec.Volumes, "paseo-home").VolumeSource = corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
			}},
			{"v2-fake-bridge-volume-only", false, func(_ *fake.Clientset, dep *appsv1.Deployment, _ *corev1.Service, _ string) {
				dep.Annotations[AnnotationStorageLayoutVersion] = environment.StorageLayoutV2
				volumeByName(dep.Spec.Template.Spec.Volumes, "paseo-home").VolumeSource = corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
				dep.Spec.Template.Spec.Volumes = append(dep.Spec.Template.Spec.Volumes, corev1.Volume{
					Name: bridgeVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
				})
			}},
			{"v2-node-port", true, func(_ *fake.Clientset, _ *appsv1.Deployment, svc *corev1.Service, _ string) {
				svc.Spec.Type = corev1.ServiceTypeNodePort
			}},
			{"v2-publish-unready", true, func(_ *fake.Clientset, _ *appsv1.Deployment, svc *corev1.Service, _ string) {
				svc.Spec.PublishNotReadyAddresses = true
			}},
			{"v2-wrong-selector", true, func(_ *fake.Clientset, _ *appsv1.Deployment, svc *corev1.Service, _ string) {
				svc.Spec.Selector = map[string]string{LabelWorker: "other"}
			}},
			{"v2-udp-bridge", true, func(_ *fake.Clientset, _ *appsv1.Deployment, svc *corev1.Service, _ string) {
				for i := range svc.Spec.Ports {
					if svc.Spec.Ports[i].Name == "bridge" {
						svc.Spec.Ports[i].Protocol = corev1.ProtocolUDP
					}
				}
			}},
			{"v2-missing-bridge-service-port", true, func(_ *fake.Clientset, _ *appsv1.Deployment, svc *corev1.Service, _ string) {
				svc.Spec.Ports[0].Port = 6767
			}},
			{"v2-shared-emptydir", true, func(_ *fake.Clientset, dep *appsv1.Deployment, _ *corev1.Service, _ string) {
				dep.Spec.Template.Spec.Containers[0].VolumeMounts = append(dep.Spec.Template.Spec.Containers[0].VolumeMounts,
					corev1.VolumeMount{Name: "paseo-home", MountPath: "/tmp/other"})
			}},
			{"v2-broken-identity-projection", true, func(_ *fake.Clientset, dep *appsv1.Deployment, _ *corev1.Service, _ string) {
				for i := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
					if dep.Spec.Template.Spec.Containers[0].VolumeMounts[i].Name == paseoIdentityVolume {
						dep.Spec.Template.Spec.Containers[0].VolumeMounts[i].ReadOnly = false
					}
				}
			}},
			{"v2-missing-server-id", true, func(cs *fake.Clientset, _ *appsv1.Deployment, _ *corev1.Service, id string) {
				secrets := cs.CoreV1().Secrets("agents")
				secret, err := secrets.Get(ctx, environment.PaseoIdentitySecretName(id), metav1.GetOptions{})
				if err != nil {
					t.Error(err)
					return
				}
				delete(secret.Data, paseoServerIDKey)
				if _, err := secrets.Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
					t.Error(err)
				}
			}},
			{"v2-missing-identity-secret", true, func(cs *fake.Clientset, _ *appsv1.Deployment, _ *corev1.Service, id string) {
				_ = cs.CoreV1().Secrets("agents").Delete(ctx, environment.PaseoIdentitySecretName(id), metav1.DeleteOptions{})
			}},
			{"v2-foreign-ownership", true, func(_ *fake.Clientset, dep *appsv1.Deployment, _ *corev1.Service, _ string) {
				dep.Labels[LabelContainerID] = "other-worker"
			}},
			{"v2-github-secret-still-rejected", true, func(_ *fake.Clientset, dep *appsv1.Deployment, _ *corev1.Service, _ string) {
				dep.Spec.Template.Spec.Volumes = append(dep.Spec.Template.Spec.Volumes, corev1.Volume{
					Name: "github-auth", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "gh-secret"}},
				})
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c, cs := configureFakeBridgeClient(t)
				id := "ctr-rej-" + tc.name
				spec := residentFixtureSpec(t, c, id, "codex", tc.v2, tc.v2, false)
				if _, err := c.Provision(ctx, spec); err != nil {
					t.Fatal(err)
				}
				dep, _ := cs.AppsV1().Deployments("agents").Get(ctx, id, metav1.GetOptions{})
				svc, _ := cs.CoreV1().Services("agents").Get(ctx, id, metav1.GetOptions{})
				tc.mutate(cs, dep, svc, id)
				_, _ = cs.AppsV1().Deployments("agents").Update(ctx, dep, metav1.UpdateOptions{})
				_, _ = cs.CoreV1().Services("agents").Update(ctx, svc, metav1.UpdateOptions{})

				cs.ClearActions()
				if err := environment.AdoptExisting(ctx, store, c, c, id, nil); err == nil {
					t.Fatalf("AdoptExisting accepted %s", tc.name)
				}
				assertNoRetainedWrites(t, cs)
				if _, err := store.GetContainer(ctx, id); err == nil {
					t.Fatalf("rejected adoption %s wrote container row", tc.name)
				}
			})
		}
	})

	t.Run("client-adopt-rechecks-live-deployment-after-inspect", func(t *testing.T) {
		c, cs := configureFakeBridgeClient(t)
		spec := residentFixtureSpec(t, c, "ctr-toctou", "codex", true, true, false)
		if _, err := c.Provision(ctx, spec); err != nil {
			t.Fatal(err)
		}
		inspected, err := c.InspectWorker(ctx, spec.ContainerID)
		if err != nil {
			t.Fatalf("InspectWorker: %v", err)
		}
		dep, _ := cs.AppsV1().Deployments("agents").Get(ctx, spec.ContainerID, metav1.GetOptions{})
		delete(dep.Annotations, AnnotationStorageLayoutVersion)
		_, _ = cs.AppsV1().Deployments("agents").Update(ctx, dep, metav1.UpdateOptions{})
		cs.ClearActions()
		if _, err := c.Adopt(ctx, inspected); !errors.Is(err, environment.ErrSpecDrift) {
			t.Fatalf("Client.Adopt missed post-inspect annotation removal: %v", err)
		}
		assertNoRetainedWrites(t, cs)
	})
}
