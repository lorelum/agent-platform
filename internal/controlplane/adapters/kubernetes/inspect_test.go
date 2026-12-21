package k8s

import (
	"context"
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite/sqlitetest"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// seedLiveWorker 现网形态的 Deployment + ConfigMap（带平台标签与 digest 镜像）。
func seedLiveWorker(t *testing.T) (*Client, *fake.Clientset) {
	t.Helper()
	one := int32(1)
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ctr-live", Namespace: "agents",
			Labels:      platformLabels(environment.WorkerSpec{ContainerID: "ctr-live", Framework: "codex"}),
			Annotations: map[string]string{AnnotationDisplayName: "live-worker"},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name:  "codex",
					Image: "ghcr.io/lorelum/agent-platform/codex-worker:baseline-v2.15",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("1Gi")},
						Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("4Gi")},
					},
					Env: []corev1.EnvVar{
						{Name: "IPC_TOKEN_FILE", Value: "/etc/ipc/token"},
						{Name: "PASEO_PASSWORD", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "happy-secrets"}, Key: "paseo-password"}}},
					},
				}}},
			},
		},
	}
	dep.Spec.Template.Spec.Volumes = []corev1.Volume{
		{Name: "workspace", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "original-project"}}},
		{Name: "codex-home", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "original-codex"}}},
		{Name: "paseo-home", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "original-paseo"}}},
		{Name: "codex-config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "ctr-live-config"}}}},
	}
	dep.Spec.Template.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "workspace", MountPath: "/workspace"}, {Name: "codex-home", MountPath: "/root/.codex"}, {Name: "paseo-home", MountPath: "/root/.paseo"}}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "ctr-live-config", Namespace: "agents"},
		Data: map[string]string{
			CMKeyConfigTOML:        "model_provider = \"gateway\"\n",
			CMKeyModelCatalogJSON:  `{"models":[]}`,
			CMKeyPaseoConfigJSON:   `{"hostnames":["localhost"]}`,
			CMKeyDesiredConfigJSON: `{"revision":7}`,
		},
	}
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	if _, err := cs.AppsV1().Deployments("agents").Create(ctx, dep, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.CoreV1().ConfigMaps("agents").Create(ctx, cm, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.CoreV1().Services("agents").Create(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "ctr-live", Labels: map[string]string{LabelWorker: "ctr-live"}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	return c, cs
}

func TestInspectWorkerDerivesSpec(t *testing.T) {
	c, _ := seedLiveWorker(t)
	spec, err := c.InspectWorker(context.Background(), "ctr-live")
	if err != nil {
		t.Fatalf("InspectWorker: %v", err)
	}
	if spec.ContainerID != "ctr-live" || spec.Name != "live-worker" || spec.Framework != "codex" || spec.Namespace != "agents" {
		t.Fatalf("基础字段不符: %+v", spec)
	}
	if len(spec.AgentImages) != 0 {
		t.Fatalf("one-piece worker inferred program images: %+v", spec.AgentImages)
	}
	if spec.Image.Repository != "ghcr.io/lorelum/agent-platform/codex-worker" || spec.Image.Tag != "baseline-v2.15" {
		t.Fatalf("镜像拆分不符: %+v", spec.Image)
	}
	if spec.Resources.Requests.CPU != "500m" || spec.Resources.Limits.Memory != "4Gi" {
		t.Fatalf("资源反推不符: %+v", spec.Resources)
	}
	if spec.Config.DesiredConfigJSON != `{"revision":7}` || spec.Config.ConfigTOML == "" {
		t.Fatalf("配置反推不符: %+v", spec.Config)
	}
	if len(spec.SecretRefs) != 1 || spec.SecretRefs[0].EnvVar != "PASEO_PASSWORD" || spec.SecretRefs[0].SecretName != "happy-secrets" {
		t.Fatalf("secretRefs 反推不符（IPC_TOKEN_FILE 静态值应跳过）: %+v", spec.SecretRefs)
	}
}

func TestAdoptCodexProgramLayouts(t *testing.T) {
	for _, tc := range []struct {
		layout string
		status string
	}{
		{"copy", "released"},
		{"image", "running"},
	} {
		t.Run(tc.layout, func(t *testing.T) {
			ctx := t.Context()
			store, _ := sqlitetest.New(t)
			c, cs, spec, refs := retainedWorker(t, false)
			deps := cs.AppsV1().Deployments(spec.Namespace)
			if tc.layout == "copy" {
				dep, err := deps.Get(ctx, refs.Deployment, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				seedCodexCopy(&dep.Spec.Template.Spec, spec)
				if _, err = deps.Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
			} else if _, err := c.Resume(ctx, spec, refs); err != nil {
				t.Fatal(err)
			}
			cs.ClearActions()
			if err := environment.AdoptExisting(ctx, store, c, c, spec.ContainerID, nil); err != nil {
				t.Fatal(err)
			}
			assertNoRetainedWrites(t, cs)
			record, err := store.GetContainer(ctx, spec.ContainerID)
			if err != nil {
				t.Fatal(err)
			}
			got, err := environment.ParseK8sRefs(record.K8sRefsJSON)
			if err != nil || got.Source != "adopted" || record.Status != tc.status || got.Combination == nil ||
				got.Combination.Agents["codex"].Reference() != imageReference(spec.AgentImages["codex"]) {
				t.Fatalf("wrong adopted state: %s %+v %v", record.Status, got.Combination, err)
			}
			if tc.layout == "copy" {
				if _, err := c.Resume(ctx, spec, refs); err != nil {
					t.Fatal(err)
				}
				dep, err := deps.Get(ctx, refs.Deployment, metav1.GetOptions{})
				if err != nil || len(dep.Spec.Template.Spec.InitContainers) != 1 || *dep.Spec.Replicas != 1 {
					t.Fatalf("wake did not retain copy: %v", err)
				}
			}
		})
	}
}

func TestInspectWorkerMissing(t *testing.T) {
	c, _ := seedLiveWorker(t)
	if _, err := c.InspectWorker(context.Background(), "ctr-none"); !errors.Is(err, environment.ErrObjectNotFound) {
		t.Fatalf("期望 environment.ErrObjectNotFound，实际 %v", err)
	}
	if _, err := c.InspectWorker(context.Background(), ""); err == nil {
		t.Fatal("空 id 应报错")
	}
}
