package k8s

import (
	"reflect"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/execution"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

func TestExecutionPodSpec(t *testing.T) {
	s := execution.ExecutionPodSpec{ID: "exec-one", Name: "ap-exec-one", SecretName: "ap-exec-one", RuntimeImage: "runtime@sha256:runtime", EnvironmentImage: "environment@sha256:environment", CPImage: "cp@sha256:cp", TokenSecretKey: "token", CollectionSecretKey: "collection", DeadlineSeconds: 321, WrapperArgs: []string{"--prompt-file", "/inputs/prompt", "--session", "session-one"}, GatewayAPI: "openai-responses", ModelID: "chosen-model", DependencyMap: `[{"from":"/deps","to":"deps"}]`, CollectDirs: []string{"workspace", "session", "logs"}, CollectExclude: []string{"workspace/deps"}}
	p := executionPod(s, false)
	if p.Namespace != "agent-executions" || p.Name != s.Name || !reflect.DeepEqual(p.Labels, map[string]string{"app.kubernetes.io/name": "ap-execution", "app.kubernetes.io/part-of": "agent-platform", "execution-id": s.ID}) {
		t.Fatal("identity/labels")
	}
	ps := p.Spec
	if ps.RestartPolicy != corev1.RestartPolicyNever || !*ps.ShareProcessNamespace || *ps.AutomountServiceAccountToken || *ps.EnableServiceLinks || *ps.ActiveDeadlineSeconds != 321 {
		t.Fatal("lifecycle/isolation")
	}
	if ps.HostNetwork || ps.HostPID || ps.HostIPC || ps.ServiceAccountName != "" {
		t.Fatal("host/service account access")
	}
	if !reflect.DeepEqual(ps.NodeSelector, map[string]string{"kubernetes.io/os": "linux", "kubernetes.io/arch": "amd64"}) || *ps.SecurityContext.FSGroup != 10001 {
		t.Fatal("platform/volume ownership")
	}
	if len(ps.InitContainers) != 2 || len(ps.Containers) != 2 {
		t.Fatal("container count")
	}
	cs := append(append([]corev1.Container{}, ps.InitContainers...), ps.Containers...)
	names := []string{"runtime", "inputs", "task", "collector"}
	images := []string{s.RuntimeImage, s.CPImage, s.EnvironmentImage, s.CPImage}
	budgets := [][6]string{{"100m", "1", "128Mi", "512Mi", "128Mi", "512Mi"}, {"100m", "1", "128Mi", "512Mi", "128Mi", "512Mi"}, {"500m", "2", "1Gi", "4Gi", "1Gi", "4Gi"}, {"100m", "250m", "128Mi", "256Mi", "128Mi", "256Mi"}}
	for i, c := range cs {
		if c.Name != names[i] || c.Image != images[i] || c.ImagePullPolicy != corev1.PullIfNotPresent {
			t.Fatalf("container %d identity", i)
		}
		sc := c.SecurityContext
		if !*sc.ReadOnlyRootFilesystem || *sc.AllowPrivilegeEscalation || sc.Privileged != nil && *sc.Privileged || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault || !reflect.DeepEqual(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) {
			t.Fatalf("%s hardening", c.Name)
		}
		if i == 3 {
			if *sc.RunAsUser != 0 || *sc.RunAsGroup != 0 || *sc.RunAsNonRoot || !reflect.DeepEqual(sc.Capabilities.Add, []corev1.Capability{"KILL", "DAC_OVERRIDE"}) {
				t.Fatal("collector privileges")
			}
		} else if *sc.RunAsUser != 10001 || *sc.RunAsGroup != 10001 || !*sc.RunAsNonRoot || len(sc.Capabilities.Add) != 0 {
			t.Fatalf("%s privileges", c.Name)
		}
		for j, k := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage} {
			req, lim := c.Resources.Requests[k], c.Resources.Limits[k]
			if req.Cmp(resource.MustParse(budgets[i][j*2])) != 0 || lim.Cmp(resource.MustParse(budgets[i][j*2+1])) != 0 {
				t.Fatalf("%s %s budget", c.Name, k)
			}
		}
		keys := 0
		for _, m := range c.VolumeMounts {
			if m.Name == "collection-key" {
				keys++
				if !m.ReadOnly || m.MountPath != "/etc/ap-exec" {
					t.Fatal("key mount")
				}
			}
		}
		if (i == 1 || i == 3) && keys != 1 || (i == 0 || i == 2) && keys != 0 {
			t.Fatalf("%s key visibility", c.Name)
		}
		tokens := 0
		for _, e := range c.Env {
			if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
				tokens++
				r := e.ValueFrom.SecretKeyRef
				if c.Name != "task" || e.Name != "AP_EXEC_TOKEN" || r.Name != s.SecretName || r.Key != s.TokenSecretKey || *r.Optional || e.Value != "" {
					t.Fatal("token reference")
				}
			}
		}
		if i == 2 && tokens != 1 || i != 2 && tokens != 0 {
			t.Fatalf("%s token visibility", c.Name)
		}
	}
	if !reflect.DeepEqual(cs[1].Command, []string{"/usr/local/bin/control-plane", "inputs"}) || !reflect.DeepEqual(cs[3].Command, []string{"/usr/local/bin/control-plane", "collector"}) || !reflect.DeepEqual(cs[2].Command, []string{"/rt/bin/ap-run"}) || !reflect.DeepEqual(cs[2].Args, s.WrapperArgs) {
		t.Fatal("entrypoints/arguments")
	}
	if cs[1].Ports[0].ContainerPort != 9000 || cs[3].Ports[0].ContainerPort != 9001 {
		t.Fatal("protocol ports")
	}
	if len(ps.Volumes) != 4 {
		t.Fatal("unexpected volume")
	}
	if v := ps.Volumes[0]; v.Name != "runtime" || v.Image == nil || v.Image.Reference != s.RuntimeImage || v.Image.PullPolicy != corev1.PullIfNotPresent {
		t.Fatalf("fixed runtime image volume: %+v", v)
	}
	for i, v := range ps.Volumes[1:3] {
		if v.EmptyDir == nil || v.EmptyDir.Medium != "" || v.EmptyDir.SizeLimit == nil {
			t.Fatal("disk budget missing")
		}
		want := []string{"2Gi", "512Mi"}[i]
		if v.EmptyDir.SizeLimit.Cmp(resource.MustParse(want)) != 0 {
			t.Fatal("volume budget")
		}
	}
	secret := ps.Volumes[3].Secret
	if secret == nil || secret.SecretName != s.SecretName || *secret.DefaultMode != 0440 || *secret.Optional || !reflect.DeepEqual(secret.Items, []corev1.KeyToPath{{Key: s.CollectionSecretKey, Path: "key"}}) {
		t.Fatal("only collection key projected")
	}
	wantMounts := []corev1.VolumeMount{{Name: "runtime", MountPath: "/rt", SubPath: "rt", ReadOnly: true}, {Name: "work", MountPath: "/workspace", SubPath: "workspace"}, {Name: "work", MountPath: "/session", SubPath: "session"}, {Name: "work", MountPath: "/inputs", SubPath: "inputs", ReadOnly: true}, {Name: "work", MountPath: "/logs", SubPath: "logs"}, {Name: "scratch", MountPath: "/scratch"}, {Name: "scratch", MountPath: "/tmp", SubPath: "tmp"}}
	if !reflect.DeepEqual(cs[2].VolumeMounts, wantMounts) {
		t.Fatal("task fixed paths/shared budgets")
	}
	if !reflect.DeepEqual(cs[3].VolumeMounts, []corev1.VolumeMount{{Name: "work", MountPath: "/work", ReadOnly: true}, {Name: "collection-key", MountPath: "/etc/ap-exec", ReadOnly: true}}) {
		t.Fatal("collector read-only work")
	}
	if !reflect.DeepEqual(cs[0].Command, []string{"/bin/sh", "-ec", "mkdir -p /work/workspace /work/session /work/inputs /work/logs /scratch/home /scratch/pi-agent /scratch/tmp"}) {
		t.Fatal("fixed subPath preparation")
	}
	env := map[string]string{}
	for _, e := range cs[2].Env {
		if e.ValueFrom == nil {
			env[e.Name] = e.Value
		}
	}
	if !reflect.DeepEqual(env, map[string]string{"AP_GATEWAY_BASE_URL": "http://gateway-exec.agents.svc.cluster.local:8082/v1", "AP_GATEWAY_API": s.GatewayAPI, "AP_MODEL_ID": s.ModelID, "AP_DEP_MAP": s.DependencyMap, "HOME": "/scratch/home", "PI_CODING_AGENT_DIR": "/scratch/pi-agent", "TMPDIR": "/scratch/tmp"}) {
		t.Fatal("wrapper environment")
	}
	if !reflect.DeepEqual(cs[3].Env, []corev1.EnvVar{{Name: "AP_EXEC_TASK_UID", Value: "10001"}, {Name: "AP_EXEC_COLLECT_DIRS", Value: "workspace,session,logs"}, {Name: "AP_EXEC_COLLECT_EXCLUDE", Value: "workspace/deps"}}) {
		t.Fatal("collection snapshot")
	}
	s.WrapperArgs[0] = "changed"
	if cs[2].Args[0] != "--prompt-file" {
		t.Fatal("renderer aliases caller arguments")
	}
}

func TestObserveExecutionRecoversCopiedRuntimeWithUnrecordedUID(t *testing.T) {
	s := execution.ExecutionPodSpec{
		ID: "exec-one", Name: "ap-exec-one", SecretName: "ap-exec-one",
		RuntimeImage: "runtime@sha256:old", EnvironmentImage: "environment@sha256:env", CPImage: "cp@sha256:cp",
		DeadlineSeconds: 120,
	}
	p := executionPod(s, false)
	p.UID = "old-pod"
	size := resource.MustParse("512Mi")
	p.Spec.Volumes[0].VolumeSource = corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &size}}
	p.Spec.InitContainers[0].Command[2] = "cp -R /rt/. /rt-out/; mkdir -p /work/workspace /work/session /work/inputs /work/logs /scratch/home /scratch/pi-agent /scratch/tmp"
	p.Spec.InitContainers[0].VolumeMounts = append([]corev1.VolumeMount{{Name: "runtime", MountPath: "/rt-out"}}, p.Spec.InitContainers[0].VolumeMounts...)
	p.Spec.Containers[0].VolumeMounts[0].SubPath = ""
	c := NewExecutionTestClient(fake.NewClientset(p))
	got, err := c.ObserveExecution(t.Context(), s, "")
	if err != nil || got.UID != string(p.UID) {
		t.Fatalf("recover old Pod = %+v, %v", got, err)
	}
}

func TestExecutionSecretListOwnership(t *testing.T) {
	labels := map[string]string{"app.kubernetes.io/name": "ap-execution", "app.kubernetes.io/part-of": "agent-platform", "execution-id": "exec-one"}
	valid := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "ap-exec-one", Namespace: ExecutionNamespace, UID: types.UID("owned"), Labels: labels}}
	wrongName := valid.DeepCopy()
	wrongName.Name = "wrong-name"
	wrongLabels := valid.DeepCopy()
	wrongLabels.Name = "ap-exec-other"
	wrongLabels.Labels["execution-id"] = "exec-other"
	wrongLabels.Labels["app.kubernetes.io/part-of"] = "other"
	noUID := valid.DeepCopy()
	noUID.Name = "ap-exec-no-uid"
	noUID.Labels["execution-id"] = "exec-no-uid"
	noUID.UID = ""
	client := NewExecutionTestClient(fake.NewClientset(valid, wrongName, wrongLabels, noUID))
	got, err := client.ListExecutionSecrets(t.Context())
	if err != nil || !reflect.DeepEqual(got, map[string]string{"exec-one": "owned"}) {
		t.Fatalf("ownership discovery: %v %v", got, err)
	}
}
