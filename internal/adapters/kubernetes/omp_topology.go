package k8s

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"github.com/lorelum/agent-platform/internal/environment"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const ompConfigVolume = "omp-config"

// readOMPModels verifies the instance-owned models.yml Secret is present, owned
// and matches the exact accepted bytes. Recovery never refills it from the
// mutable profile.
func (c *Client) readOMPModels(ctx context.Context, spec environment.WorkerSpec) error {
	if spec.OMP == nil {
		return nil
	}
	name := OMPModelsSecretName(spec.ContainerID)
	secret, err := c.clientset.CoreV1().Secrets(c.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("%w: instance OMP models Secret %s; explicit re-apply required", environment.ErrObjectNotFound, name)
	}
	if err != nil {
		return fmt.Errorf("get instance OMP models Secret: %w", err)
	}
	if err := verifyOwnership("omp models secret", name, secret.Labels, ompInstanceSecretLabels(spec.ContainerID)); err != nil {
		return err
	}
	data := secret.Data[OMPModelsKey]
	sum := sha256.Sum256(data)
	if len(data) == 0 || hex.EncodeToString(sum[:]) != spec.OMP.ModelsSHA256 {
		return fmt.Errorf("%w: instance OMP models Secret %s differs from the accepted snapshot", environment.ErrSpecDrift, name)
	}
	return nil
}

// projectedConfigMapName extracts a projected ConfigMap source name.
func projectedConfigMapName(volume corev1.Volume) string {
	if volume.Projected == nil {
		return ""
	}
	for _, source := range volume.Projected.Sources {
		if source.ConfigMap != nil {
			return source.ConfigMap.Name
		}
	}
	return ""
}

// projectedSecretName extracts a projected Secret source name.
func projectedSecretName(volume corev1.Volume) string {
	if volume.Projected == nil {
		return ""
	}
	for _, source := range volume.Projected.Sources {
		if source.Secret != nil {
			return source.Secret.Name
		}
	}
	return ""
}

// sameVolumeReference compares only platform-owned reference fields, ignoring
// apiserver default modes.
func sameVolumeReference(live, want corev1.Volume) bool {
	if live.Name != want.Name {
		return false
	}
	switch {
	case want.PersistentVolumeClaim != nil:
		return live.PersistentVolumeClaim != nil && live.PersistentVolumeClaim.ClaimName == want.PersistentVolumeClaim.ClaimName
	case want.ConfigMap != nil:
		return live.ConfigMap != nil && live.ConfigMap.Name == want.ConfigMap.Name
	case want.Secret != nil:
		return live.Secret != nil && live.Secret.SecretName == want.Secret.SecretName
	case want.Projected != nil:
		return live.Projected != nil && sameProjectedSources(live.Projected.Sources, want.Projected.Sources)
	case want.EmptyDir != nil:
		return live.EmptyDir != nil
	}
	return false
}

func sameProjectedSources(live, want []corev1.VolumeProjection) bool {
	if len(live) != len(want) {
		return false
	}
	for i := range want {
		l, w := live[i], want[i]
		switch {
		case w.ConfigMap != nil:
			if l.ConfigMap == nil || l.ConfigMap.Name != w.ConfigMap.Name || !sameKeyToPath(l.ConfigMap.Items, w.ConfigMap.Items) {
				return false
			}
		case w.Secret != nil:
			if l.Secret == nil || l.Secret.Name != w.Secret.Name || !sameKeyToPath(l.Secret.Items, w.Secret.Items) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func sameKeyToPath(live, want []corev1.KeyToPath) bool {
	if len(live) != len(want) {
		return false
	}
	for i := range want {
		if live[i].Key != want[i].Key || live[i].Path != want[i].Path {
			return false
		}
	}
	return true
}
