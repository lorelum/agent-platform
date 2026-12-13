package k8s

import (
	"bytes"
	"context"
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/native/paseo"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"
	"testing"
)

func TestPaseoIdentityProjection(t *testing.T) {
	b, err := renderWorker(testSpec())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range b.Deployment.Spec.Template.Spec.Containers[0].VolumeMounts {
		if m.MountPath == "/root/.paseo/daemon-keypair.json" {
			found = m.Name == "paseo-identity" && m.ReadOnly && m.SubPath == "daemon-keypair.json"
		}
	}
	if !found {
		t.Fatal("Paseo identity is not mounted read-only outside the PVC")
	}
}

func TestPaseoIdentityMissingNeverRegeneratesOnRecovery(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	spec := testSpec()
	if _, err := c.Provision(ctx, spec); err != nil {
		t.Fatal(err)
	}
	_ = cs.CoreV1().Secrets(spec.Namespace).Delete(ctx, spec.ContainerID+"-paseo-identity", metav1.DeleteOptions{})
	cs.ClearActions()
	if _, err := c.Provision(ctx, spec); err == nil {
		t.Fatal("provision regenerated or ignored a missing retained identity")
	}
	assertNoRetainedWrites(t, cs)
}

func TestPaseoIdentityLifecycle(t *testing.T) {
	for _, adopted := range []bool{false, true} {
		t.Run(map[bool]string{false: "provisioned", true: "adopted"}[adopted], func(t *testing.T) {
			c, cs, spec, refs := retainedWorker(t, adopted)
			ctx := context.Background()
			name := environment.PaseoIdentitySecretName(spec.ContainerID)
			sec, err := cs.CoreV1().Secrets(spec.Namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			original := append([]byte(nil), sec.Data[paseo.IdentityFilename]...)
			password, err := c.ReadPaseoPassword(ctx, spec.ContainerID)
			if err != nil {
				t.Fatal(err)
			}
			if err := paseo.ValidateIdentity(original); err != nil {
				t.Fatal(err)
			}
			if sec.Immutable == nil || !*sec.Immutable {
				t.Fatal("identity is mutable")
			}
			if _, err := c.Resume(ctx, spec, refs); err != nil {
				t.Fatal(err)
			}
			if err := c.Restart(ctx, refs); err != nil {
				t.Fatal(err)
			}
			spec.ExistingRefs = &refs
			spec.Image.Tag = "baseline-v2.99"
			if _, err := c.Reconcile(ctx, spec); err != nil {
				t.Fatal(err)
			}
			if err := c.DeleteIPCToken(ctx, spec.ContainerID); err != nil {
				t.Fatal(err)
			}
			sec, err = cs.CoreV1().Secrets(spec.Namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			currentPassword, err := c.ReadPaseoPassword(ctx, spec.ContainerID)
			if err != nil || currentPassword != password {
				t.Fatal("retained lifecycle changed the direct password")
			}
			if !bytes.Equal(original, sec.Data[paseo.IdentityFilename]) {
				t.Fatal("lifecycle changed the identity")
			}
			listed, err := c.ListManaged(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(listed) != 1 || listed[0].Secret == name {
				t.Fatal("identity was confused with disposable IPC token")
			}
			if err := c.DeleteWithPVCs(ctx, refs); err != nil {
				t.Fatal(err)
			}
			if _, err := cs.CoreV1().Secrets(spec.Namespace).Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				t.Fatal("purge retained identity")
			}
			if _, err := cs.CoreV1().Secrets(spec.Namespace).Get(ctx, passwordSecretName(spec.ContainerID), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				t.Fatal("purge retained direct password")
			}
		})
	}
}

func TestPaseoIdentityInvalidStopsBeforeWrites(t *testing.T) {
	for _, name := range []string{"missing", "invalid", "foreign", "mutable"} {
		for _, operation := range []string{"resume", "reconcile", "restart", "provision"} {
			t.Run(name+"/"+operation, func(t *testing.T) {
				c, cs, spec, refs := retainedWorker(t, false)
				ctx := context.Background()
				key := environment.PaseoIdentitySecretName(spec.ContainerID)
				sec, err := cs.CoreV1().Secrets(spec.Namespace).Get(ctx, key, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				switch name {
				case "missing":
					err = cs.CoreV1().Secrets(spec.Namespace).Delete(ctx, key, metav1.DeleteOptions{})
				case "invalid":
					sec.Data[paseo.IdentityFilename] = []byte("{}")
					_, err = cs.CoreV1().Secrets(spec.Namespace).Update(ctx, sec, metav1.UpdateOptions{})
				case "foreign":
					sec.Labels[LabelContainerID] = "another-worker"
					_, err = cs.CoreV1().Secrets(spec.Namespace).Update(ctx, sec, metav1.UpdateOptions{})
				case "mutable":
					sec.Immutable = nil
					_, err = cs.CoreV1().Secrets(spec.Namespace).Update(ctx, sec, metav1.UpdateOptions{})
				}
				if err != nil {
					t.Fatal(err)
				}
				cs.ClearActions()
				switch operation {
				case "resume":
					_, err = c.Resume(ctx, spec, refs)
				case "reconcile":
					spec.ExistingRefs = &refs
					_, err = c.Reconcile(ctx, spec)
				case "restart":
					err = c.Restart(ctx, refs)
				case "provision":
					_, err = c.Provision(ctx, spec)
				}
				if err == nil {
					t.Fatal("invalid identity accepted")
				}
				if name == "missing" && !errors.Is(err, environment.ErrObjectNotFound) {
					t.Fatal(err)
				}
				assertNoRetainedWrites(t, cs)
			})
		}
	}
}

func TestPaseoIdentityMountDriftNeverTriggersReplacement(t *testing.T) {
	for _, drift := range []string{"missing_volume", "missing_mount", "writable", "wrong_secret", "wrong_subpath", "optional", "redirected_home"} {
		t.Run(drift, func(t *testing.T) {
			c, cs, spec, refs := retainedWorker(t, false)
			ctx := context.Background()
			dep, err := cs.AppsV1().Deployments(spec.Namespace).Get(ctx, refs.Deployment, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			for i, v := range dep.Spec.Template.Spec.Volumes {
				if v.Name == paseoIdentityVolume {
					switch drift {
					case "missing_volume":
						dep.Spec.Template.Spec.Volumes = append(dep.Spec.Template.Spec.Volumes[:i], dep.Spec.Template.Spec.Volumes[i+1:]...)
					case "wrong_secret":
						dep.Spec.Template.Spec.Volumes[i].Secret.SecretName = "another-secret"
					case "optional":
						yes := true
						dep.Spec.Template.Spec.Volumes[i].Secret.Optional = &yes
					}
					break
				}
			}
			mounts := dep.Spec.Template.Spec.Containers[0].VolumeMounts
			for i, m := range mounts {
				if m.Name == paseoIdentityVolume {
					switch drift {
					case "missing_mount":
						mounts = append(mounts[:i], mounts[i+1:]...)
					case "writable":
						mounts[i].ReadOnly = false
					case "wrong_subpath":
						mounts[i].SubPath = "other"
					}
					break
				}
			}
			if drift == "redirected_home" {
				for i, e := range dep.Spec.Template.Spec.Containers[0].Env {
					if e.Name == "PASEO_HOME" {
						dep.Spec.Template.Spec.Containers[0].Env[i].Value = "/workspace/unprotected"
					}
				}
			}
			dep.Spec.Template.Spec.Containers[0].VolumeMounts = mounts
			if _, err := cs.AppsV1().Deployments(spec.Namespace).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			spec.ExistingRefs = &refs
			cs.ClearActions()
			if _, err := c.Resume(ctx, spec, refs); !errors.Is(err, environment.ErrSpecDrift) {
				t.Fatalf("resume: %v", err)
			}
			if _, err := c.Reconcile(ctx, spec); !errors.Is(err, environment.ErrSpecDrift) {
				t.Fatalf("reconcile: %v", err)
			}
			if err := c.Restart(ctx, refs); !errors.Is(err, environment.ErrSpecDrift) {
				t.Fatalf("restart: %v", err)
			}
			assertNoRetainedWrites(t, cs)
		})
	}
}

func TestPaseoIdentityLegacyConfigActivationStaysNonDestructive(t *testing.T) {
	c, cs, spec, refs := retainedWorker(t, false)
	ctx := context.Background()
	dep, err := cs.AppsV1().Deployments(spec.Namespace).Get(ctx, refs.Deployment, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var volumes []corev1.Volume
	for _, v := range dep.Spec.Template.Spec.Volumes {
		if v.Name != paseoIdentityVolume {
			volumes = append(volumes, v)
		}
	}
	dep.Spec.Template.Spec.Volumes = volumes
	var mounts []corev1.VolumeMount
	for _, m := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
		if m.Name != paseoIdentityVolume {
			mounts = append(mounts, m)
		}
	}
	dep.Spec.Template.Spec.Containers[0].VolumeMounts = mounts
	if _, err := cs.AppsV1().Deployments(spec.Namespace).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := cs.CoreV1().Secrets(spec.Namespace).Delete(ctx, environment.PaseoIdentitySecretName(spec.ContainerID), metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	spec.ExistingRefs = &refs
	spec.Config.ModelCatalogJSON = `{"models":[]}`
	cs.ClearActions()
	if _, err := c.ReconcileConfig(ctx, spec); err != nil {
		t.Fatal(err)
	}
	for _, a := range cs.Actions() {
		if a.GetVerb() != "get" && a.GetVerb() != "list" && a.GetResource().Resource != "configmaps" {
			t.Fatal("config activation wrote outside ConfigMap")
		}
	}
}

func TestPaseoIdentityForeignSecretBlocksWholePurge(t *testing.T) {
	c, cs := newFakeOperator(t)
	spec := testSpec()
	ctx := context.Background()
	refs, err := c.Provision(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	sec, err := cs.CoreV1().Secrets(spec.Namespace).Get(ctx, environment.PaseoIdentitySecretName(spec.ContainerID), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sec.Labels[LabelWorker] = "foreign"
	if _, err := cs.CoreV1().Secrets(spec.Namespace).Update(ctx, sec, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	cs.ClearActions()
	if err := c.DeleteWithPVCs(ctx, refs); !errors.Is(err, environment.ErrConflict) {
		t.Fatal("foreign identity was not protected")
	}
	assertNoRetainedWrites(t, cs)
}

func TestPaseoIdentityMissingWithRetainedPVCCannotInitialize(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	spec := testSpec()
	bundle, err := renderWorker(spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.CoreV1().PersistentVolumeClaims(spec.Namespace).Create(ctx, &bundle.PVCs[2], metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	cs.ClearActions()
	if _, err := c.Provision(ctx, spec); !errors.Is(err, environment.ErrObjectNotFound) {
		t.Fatal("retained PVC was treated as a new instance")
	}
	assertNoRetainedWrites(t, cs)
}

func TestPaseoIdentityConcurrentCreationReusesWinner(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	spec := testSpec()
	data, err := paseo.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	immutable := true
	winner := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: environment.PaseoIdentitySecretName(spec.ContainerID), Namespace: spec.Namespace, Labels: platformLabels(spec)}, Immutable: &immutable, Data: map[string][]byte{paseo.IdentityFilename: data}}
	cs.PrependReactor("create", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		sec := a.(k8stesting.CreateAction).GetObject().(*corev1.Secret)
		if sec.Name != winner.Name {
			return false, nil, nil
		}
		if err := cs.Tracker().Add(winner); err != nil {
			t.Fatal(err)
		}
		return true, nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "secrets"}, sec.Name)
	})
	if _, err := c.Provision(ctx, spec); err != nil {
		t.Fatal(err)
	}
	got, err := cs.CoreV1().Secrets(spec.Namespace).Get(ctx, winner.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, got.Data[paseo.IdentityFilename]) {
		t.Fatal("concurrent identity overwritten")
	}
}

func TestProvisionRejectsInvalidPaseoSecretsReturnedByCreate(t *testing.T) {
	for _, secretKind := range []string{"password", "identity"} {
		t.Run(secretKind, func(t *testing.T) {
			c, cs := newFakeOperator(t)
			spec := testSpec()
			name := passwordSecretName(spec.ContainerID)
			if secretKind == "identity" {
				name = environment.PaseoIdentitySecretName(spec.ContainerID)
			}
			cs.PrependReactor("create", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
				sec := a.(k8stesting.CreateAction).GetObject().(*corev1.Secret)
				if sec.Name != name {
					return false, nil, nil
				}
				admitted := sec.DeepCopy()
				immutable := false
				admitted.Immutable = &immutable
				return true, admitted, cs.Tracker().Create(a.GetResource(), admitted, a.GetNamespace())
			})
			if _, err := c.Provision(t.Context(), spec); !errors.Is(err, environment.ErrSpecDrift) {
				t.Fatalf("mutable Paseo %s Secret did not block provision: %v", secretKind, err)
			}
			if _, err := cs.AppsV1().Deployments(spec.Namespace).Get(t.Context(), spec.ContainerID, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				t.Fatalf("deployment must not be created with an invalid Secret: %v", err)
			}
		})
	}
}

func TestPaseoIdentityHomeCannotBeRedirected(t *testing.T) {
	spec := testSpec()
	spec.SecretRefs = append(spec.SecretRefs, environment.SecretRef{EnvVar: "PASEO_HOME", SecretName: "other", Key: "home"})
	if _, err := renderWorker(spec); !errors.Is(err, environment.ErrInvalidSpec) {
		t.Fatal("identity home override accepted")
	}
}
