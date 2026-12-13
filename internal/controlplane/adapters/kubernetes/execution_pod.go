package k8s

import (
	"strconv"
	"strings"

	"github.com/lorelum/agent-platform/internal/controlplane/execution"
	execpod "github.com/lorelum/agent-platform/internal/controlplane/execution/pod"
	"github.com/lorelum/agent-platform/internal/controlplane/native/pi"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func piRuntimeVolume(ref string) corev1.Volume {
	return corev1.Volume{
		Name: "runtime",
		VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{
			Reference: ref, PullPolicy: corev1.PullIfNotPresent,
		}},
	}
}

func piRuntimeMount() corev1.VolumeMount {
	return corev1.VolumeMount{Name: "runtime", MountPath: "/rt", SubPath: "rt", ReadOnly: true}
}

func executionPod(s execution.ExecutionPodSpec, copyRuntime bool) *corev1.Pod {
	const uid int64 = 10001
	gatewayBase := "http://gateway-exec.agents.svc.cluster.local:8082"
	security := func(root bool) *corev1.SecurityContext {
		sc := &corev1.SecurityContext{RunAsNonRoot: ptr.To(!root), RunAsUser: ptr.To(uid), RunAsGroup: ptr.To(uid), ReadOnlyRootFilesystem: ptr.To(true), AllowPrivilegeEscalation: ptr.To(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}, SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}
		if root {
			sc.RunAsUser = ptr.To(int64(0))
			sc.RunAsGroup = ptr.To(int64(0))
			sc.Capabilities.Add = []corev1.Capability{"KILL", "DAC_OVERRIDE"}
		}
		return sc
	}
	budget := func(cpuReq, cpuLimit, memReq, memLimit, diskReq, diskLimit string) corev1.ResourceRequirements {
		return corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpuReq), corev1.ResourceMemory: resource.MustParse(memReq), corev1.ResourceEphemeralStorage: resource.MustParse(diskReq)}, Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpuLimit), corev1.ResourceMemory: resource.MustParse(memLimit), corev1.ResourceEphemeralStorage: resource.MustParse(diskLimit)}}
	}
	initBudget := budget("100m", "1", "128Mi", "512Mi", "128Mi", "512Mi")
	keyMount := corev1.VolumeMount{Name: "collection-key", MountPath: "/etc/ap-exec", ReadOnly: true}
	// The trusted runtime image supplies BusyBox. Create subPaths as the task UID
	// before kubelet mounts them; kubelet-created missing subPaths can be root-owned.
	runtime := corev1.Container{
		Name: "runtime", Image: s.RuntimeImage, ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"/bin/sh", "-ec", "mkdir -p /work/workspace /work/session /work/inputs /work/logs " + strings.Join(pi.ExecutionDirectories(), " ")},
		SecurityContext: security(false), Resources: initBudget,
		VolumeMounts: []corev1.VolumeMount{{Name: "work", MountPath: "/work"}, {Name: "scratch", MountPath: "/scratch"}},
	}
	inputs := corev1.Container{Name: "inputs", Image: s.CPImage, ImagePullPolicy: corev1.PullIfNotPresent, Command: []string{"/usr/local/bin/control-plane", "inputs"}, SecurityContext: security(false), Resources: *initBudget.DeepCopy(), Ports: []corev1.ContainerPort{{Name: "inputs", ContainerPort: execpod.InputsPort}}, VolumeMounts: []corev1.VolumeMount{{Name: "work", MountPath: "/work"}, keyMount}}
	taskEnv := make([]corev1.EnvVar, 0, 8)
	for _, variable := range pi.ExecutionEnvironment(gatewayBase, s.GatewayAPI, s.ModelID, s.DependencyMap) {
		taskEnv = append(taskEnv, corev1.EnvVar{Name: variable.Name, Value: variable.Value})
	}
	taskEnv = append(taskEnv, corev1.EnvVar{Name: "AP_EXEC_TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: s.SecretName}, Key: s.TokenSecretKey, Optional: ptr.To(false)}}})
	runtimeMount := piRuntimeMount()
	empty := func(name, size string) corev1.Volume {
		return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr.To(resource.MustParse(size))}}}
	}
	var runtimeVolume corev1.Volume
	if copyRuntime {
		// Match Pods created by an older CP whose UID was not yet persisted.
		runtimeVolume = empty("runtime", "512Mi")
		runtime.Command[2] = "cp -R /rt/. /rt-out/; " + runtime.Command[2]
		runtime.VolumeMounts = append([]corev1.VolumeMount{{Name: "runtime", MountPath: "/rt-out"}}, runtime.VolumeMounts...)
		runtimeMount.SubPath = ""
	} else {
		runtimeVolume = piRuntimeVolume(s.RuntimeImage)
	}
	task := corev1.Container{Name: "task", Image: s.EnvironmentImage, ImagePullPolicy: corev1.PullIfNotPresent, Command: []string{"/rt/bin/ap-run"}, Args: append([]string(nil), s.WrapperArgs...), WorkingDir: "/workspace", SecurityContext: security(false), Resources: budget("500m", "2", "1Gi", "4Gi", "1Gi", "4Gi"), Env: taskEnv, VolumeMounts: []corev1.VolumeMount{runtimeMount, {Name: "work", MountPath: "/workspace", SubPath: "workspace"}, {Name: "work", MountPath: "/session", SubPath: "session"}, {Name: "work", MountPath: "/inputs", SubPath: "inputs", ReadOnly: true}, {Name: "work", MountPath: "/logs", SubPath: "logs"}, {Name: "scratch", MountPath: "/scratch"}, {Name: "scratch", MountPath: "/tmp", SubPath: "tmp"}}}
	collector := corev1.Container{Name: "collector", Image: s.CPImage, ImagePullPolicy: corev1.PullIfNotPresent, Command: []string{"/usr/local/bin/control-plane", "collector"}, SecurityContext: security(true), Resources: budget("100m", "250m", "128Mi", "256Mi", "128Mi", "256Mi"), Ports: []corev1.ContainerPort{{Name: "collector", ContainerPort: execpod.CollectorPort}}, Env: []corev1.EnvVar{{Name: execpod.EnvTaskUID, Value: strconv.FormatInt(uid, 10)}, {Name: execpod.EnvCollectDirs, Value: strings.Join(s.CollectDirs, ",")}, {Name: execpod.EnvCollectExclude, Value: strings.Join(s.CollectExclude, ",")}}, VolumeMounts: []corev1.VolumeMount{{Name: "work", MountPath: "/work", ReadOnly: true}, keyMount}}
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: s.Name, Namespace: "agent-executions", Labels: map[string]string{"app.kubernetes.io/name": "ap-execution", "app.kubernetes.io/part-of": "agent-platform", "execution-id": s.ID}}, Spec: corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyNever, ShareProcessNamespace: ptr.To(true), AutomountServiceAccountToken: ptr.To(false), EnableServiceLinks: ptr.To(false), ActiveDeadlineSeconds: ptr.To(s.DeadlineSeconds),
		NodeSelector: map[string]string{"kubernetes.io/os": "linux", "kubernetes.io/arch": "amd64"}, SecurityContext: &corev1.PodSecurityContext{FSGroup: ptr.To(uid)}, InitContainers: []corev1.Container{runtime, inputs}, Containers: []corev1.Container{task, collector},
		Volumes: []corev1.Volume{runtimeVolume, empty("work", "2Gi"), empty("scratch", "512Mi"), {Name: "collection-key", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: s.SecretName, Items: []corev1.KeyToPath{{Key: s.CollectionSecretKey, Path: "key"}}, DefaultMode: ptr.To(int32(0440)), Optional: ptr.To(false)}}}},
	}}
}
