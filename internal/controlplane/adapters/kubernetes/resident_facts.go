package k8s

import (
	"fmt"
	"strings"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/workercontract/residentagents"

	appsv1 "k8s.io/api/apps/v1"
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
// workspace always requires a PVC; /root/.paseo always requires either a PVC
// (legacy) or an exclusive writable emptyDir (storage layout v2); agent state
// volumes and worker-content are optional PVCs according to the selected set.
func residentVolumeClaims(pod corev1.PodSpec) (map[string]string, error) {
	return residentVolumeClaimsWith(residentagents.Default(), pod)
}

func residentVolumeClaimsWith(manifest residentagents.Manifest, pod corev1.PodSpec) (map[string]string, error) {
	if len(pod.Containers) != 1 {
		return nil, fmt.Errorf("%w: single resident container required", environment.ErrSpecDrift)
	}
	volumes := make(map[string]corev1.Volume, len(pod.Volumes))
	for _, volume := range pod.Volumes {
		if _, dup := volumes[volume.Name]; dup {
			return nil, fmt.Errorf("%w: duplicate volume name %s", environment.ErrSpecDrift, volume.Name)
		}
		volumes[volume.Name] = volume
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
	seenClaims := make(map[string]string)
	for path, role := range pathToRole {
		var matched *corev1.VolumeMount
		for i := range pod.Containers[0].VolumeMounts {
			mount := &pod.Containers[0].VolumeMounts[i]
			if mount.MountPath != path {
				continue
			}
			if matched != nil {
				return nil, fmt.Errorf("%w: duplicate mount for %s", environment.ErrSpecDrift, role)
			}
			matched = mount
		}
		if matched == nil {
			if !optional[path] {
				return nil, fmt.Errorf("%w: mount evidence missing for %s", environment.ErrIncomplete, role)
			}
			continue
		}
		if matched.SubPath != "" || matched.SubPathExpr != "" {
			return nil, fmt.Errorf("%w: retained %s uses unsupported subPath", environment.ErrSpecDrift, role)
		}
		volume, ok := volumes[matched.Name]
		if !ok {
			return nil, fmt.Errorf("%w: mount %s references missing volume %s", environment.ErrSpecDrift, role, matched.Name)
		}
		if role == "paseo-home" && volume.EmptyDir != nil {
			if volume.PersistentVolumeClaim != nil || matched.ReadOnly || countVolumeMountReferences(pod, volume.Name) != 1 {
				return nil, fmt.Errorf("%w: paseo-home emptyDir mount must be writable and exclusive", environment.ErrSpecDrift)
			}
			continue
		}
		if volume.PersistentVolumeClaim == nil || volume.PersistentVolumeClaim.ClaimName == "" {
			return nil, fmt.Errorf("%w: retained %s must use PVC", environment.ErrSpecDrift, role)
		}
		claimName := volume.PersistentVolumeClaim.ClaimName
		if prevRole, dup := seenClaims[claimName]; dup {
			return nil, fmt.Errorf("%w: PVC %s shared by %s and %s", environment.ErrSpecDrift, claimName, prevRole, role)
		}
		seenClaims[claimName] = role
		claims[role] = claimName
	}
	return claims, nil
}

func countVolumeMountReferences(pod corev1.PodSpec, volumeName string) int {
	refs := 0
	for _, c := range pod.Containers {
		for _, m := range c.VolumeMounts {
			if m.Name == volumeName {
				refs++
			}
		}
	}
	for _, c := range pod.InitContainers {
		for _, m := range c.VolumeMounts {
			if m.Name == volumeName {
				refs++
			}
		}
	}
	return refs
}

func validateLiveDeploymentStorageLayout(manifest residentagents.Manifest, dep *appsv1.Deployment, expectedLayout string, allowMissingV2Annotation bool) (map[string]string, error) {
	depLayout := dep.Annotations[AnnotationStorageLayoutVersion]
	if err := environment.ValidateStorageLayoutVersion(depLayout); err != nil {
		return nil, err
	}
	if expectedLayout != environment.StorageLayoutV2 && depLayout != "" {
		return nil, fmt.Errorf("%w: legacy deployment carries unexpected storage layout annotation %q", environment.ErrSpecDrift, depLayout)
	}
	if expectedLayout == environment.StorageLayoutV2 && depLayout != environment.StorageLayoutV2 && !allowMissingV2Annotation {
		return nil, fmt.Errorf("%w: storage layout v2 requires explicit Deployment annotation", environment.ErrSpecDrift)
	}
	claims, err := residentVolumeClaimsWith(manifest, dep.Spec.Template.Spec)
	if err != nil {
		return nil, err
	}
	if expectedLayout == environment.StorageLayoutV2 {
		if claims["paseo-home"] != "" {
			return nil, fmt.Errorf("%w: storage layout v2 requires exclusive emptyDir at /root/.paseo", environment.ErrSpecDrift)
		}
		if !isBridgeDeployment(dep) {
			return nil, fmt.Errorf("%w: storage layout v2 requires a Bridge deployment", environment.ErrSpecDrift)
		}
	} else if claims["paseo-home"] == "" {
		return nil, fmt.Errorf("%w: legacy storage layout requires PVC at /root/.paseo", environment.ErrSpecDrift)
	}
	return claims, nil
}
