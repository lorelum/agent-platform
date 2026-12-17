package k8s

import (
	"fmt"
	"strings"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/workercontract/residentagents"

	corev1 "k8s.io/api/core/v1"
)

func splitImage(image string) environment.ImageSpec {
	colon := strings.LastIndex(image, ":")
	if colon <= strings.LastIndex(image, "/") {
		return environment.ImageSpec{Repository: image}
	}
	return environment.ImageSpec{Repository: image[:colon], Tag: image[colon+1:]}
}

// Roles come from actual mount paths, not PVC names or inventory ordering.
// workspace and paseo-home always exist; agent state volumes and worker-content
// are optional according to the selected agent set.
func residentVolumeClaims(pod corev1.PodSpec) (map[string]string, error) {
	return residentVolumeClaimsWith(residentagents.Default(), pod)
}

func residentVolumeClaimsWith(manifest residentagents.Manifest, pod corev1.PodSpec) (map[string]string, error) {
	if len(pod.Containers) != 1 {
		return nil, fmt.Errorf("%w: single resident container required", environment.ErrSpecDrift)
	}
	claims := make(map[string]string)
	pathToRole := map[string]string{
		"/workspace":              "workspace",
		"/root/.paseo":            "paseo-home",
		"/var/lib/worker-content": "worker-content",
	}
	optional := map[string]bool{
		"/var/lib/worker-content": true,
	}
	for _, agent := range manifest.Agents() {
		if agent.StateVolume == nil {
			continue
		}
		pathToRole[agent.StateVolume.MountPath] = agent.StateVolume.Role
		optional[agent.StateVolume.MountPath] = true
	}
	for path, role := range pathToRole {
		for _, mount := range pod.Containers[0].VolumeMounts {
			if mount.MountPath != path {
				continue
			}
			if mount.SubPath != "" || mount.SubPathExpr != "" {
				return nil, fmt.Errorf("%w: retained %s uses unsupported subPath", environment.ErrSpecDrift, role)
			}
			for _, volume := range pod.Volumes {
				if volume.Name == mount.Name && volume.PersistentVolumeClaim != nil {
					claims[role] = volume.PersistentVolumeClaim.ClaimName
				}
			}
		}
		if claims[role] == "" && !optional[path] {
			return nil, fmt.Errorf("%w: PVC mount evidence missing for %s", environment.ErrIncomplete, role)
		}
	}
	return claims, nil
}
