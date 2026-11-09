package k8s

import (
	"fmt"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"github.com/lorelum/agent-platform/internal/environment"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"regexp"
)

var projectedLarkApp = regexp.MustCompile(`^cli_[A-Za-z0-9]+$`)

func projectLark(dep *appsv1.Deployment, spec environment.WorkerSpec) error {
	if spec.LarkVersion != "" && spec.LarkVersion != connections.LarkVersion {
		return fmt.Errorf("%w: unsupported Lark version", environment.ErrInvalidSpec)
	}
	config := spec.Config
	if config.LarkConfigID != "" && (spec.LarkVersion == "" || !spec.WorkerContent || !larkID.MatchString(config.LarkConfigID) || !projectedLarkApp.MatchString(config.LarkAppID) || config.LarkSecret != config.LarkConfigID+"-app" || (config.LarkBrand != "feishu" && config.LarkBrand != "lark")) {
		return fmt.Errorf("%w: incomplete Lark projection", environment.ErrInvalidSpec)
	}
	if spec.LarkVersion == "" {
		return nil
	}
	if dep.Spec.Template.Annotations == nil {
		dep.Spec.Template.Annotations = map[string]string{}
	}
	dep.Spec.Template.Annotations["agentplatform.io/lark-version"] = spec.LarkVersion
	if config.LarkConfigID == "" {
		return nil
	}
	mode := int32(0400)
	dep.Spec.Template.Spec.Volumes = append(dep.Spec.Template.Spec.Volumes, corev1.Volume{Name: "lark-app", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: config.LarkSecret, DefaultMode: &mode, Items: []corev1.KeyToPath{{Key: "app-secret", Path: "app-secret"}, {Key: "revision", Path: "revision"}}}}})
	worker := &dep.Spec.Template.Spec.Containers[0]
	worker.VolumeMounts = append(worker.VolumeMounts, corev1.VolumeMount{Name: "lark-app", MountPath: "/etc/platform-lark", ReadOnly: true})
	root := "/var/lib/worker-content/lark/" + config.LarkConfigID
	worker.Env = append(worker.Env, corev1.EnvVar{Name: "PLATFORM_LARK_CONFIG_ID", Value: config.LarkConfigID}, corev1.EnvVar{Name: "PLATFORM_LARK_APP_ID", Value: config.LarkAppID}, corev1.EnvVar{Name: "PLATFORM_LARK_BRAND", Value: config.LarkBrand}, corev1.EnvVar{Name: "LARKSUITE_CLI_CONFIG_DIR", Value: root + "/config"}, corev1.EnvVar{Name: "LARKSUITE_CLI_DATA_DIR", Value: root + "/data"})
	return nil
}
