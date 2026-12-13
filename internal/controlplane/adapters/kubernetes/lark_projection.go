package k8s

import (
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

func projectLark(dep *appsv1.Deployment, spec environment.WorkerSpec) error {
	if spec.LarkVersion != "" && spec.LarkVersion != connections.LarkVersion {
		return fmt.Errorf("%w: unsupported Lark version", environment.ErrInvalidSpec)
	}
	if spec.LarkVersion == "" {
		return nil
	}
	if !spec.WorkerContent {
		return fmt.Errorf("%w: Lark native state requires worker-content", environment.ErrInvalidSpec)
	}
	if dep.Spec.Template.Annotations == nil {
		dep.Spec.Template.Annotations = map[string]string{}
	}
	dep.Spec.Template.Annotations["agentplatform.io/lark-version"] = spec.LarkVersion
	mode := int32(0400)
	dep.Spec.Template.Spec.Volumes = append(dep.Spec.Template.Spec.Volumes, corev1.Volume{Name: "lark-app", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: spec.ContainerID + "-lark", DefaultMode: &mode}}})
	worker := &dep.Spec.Template.Spec.Containers[0]
	worker.VolumeMounts = append(worker.VolumeMounts, corev1.VolumeMount{Name: "lark-app", MountPath: "/etc/platform-lark", ReadOnly: true})
	return nil
}
