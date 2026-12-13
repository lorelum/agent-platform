package k8s

import (
	"fmt"
	"strings"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"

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
// workspace and paseo-home always exist; codex-home and omp-state are optional
// according to the selected agent set (codex-only Pods stay unchanged).
func residentVolumeClaims(pod corev1.PodSpec) (map[string]string, error) {
	if len(pod.Containers) != 1 {
		return nil, fmt.Errorf("%w: single resident container required", environment.ErrSpecDrift)
	}
	claims := make(map[string]string)
	optional := map[string]bool{"/root/.codex": true, "/var/lib/omp-state": true, "/var/lib/worker-content": true}
	for path, role := range map[string]string{
		"/workspace":              "workspace",
		"/root/.codex":            "codex-home",
		"/root/.paseo":            "paseo-home",
		"/var/lib/omp-state":      "omp-state",
		"/var/lib/worker-content": "worker-content",
	} {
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
