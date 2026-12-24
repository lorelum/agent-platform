package k8s

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

const (
	LabelSandboxID           = "ap.sandbox/id"
	SandboxAppName           = "ap-sandbox"
	sandboxActiveDeadlinePad = 60 // seconds backstop above deadlineAt
	sandboxTLSSecretMode     = int32(0440)
)

// SandboxPodSpec defines the validated, immutable inputs for rendering a Slice A
// offline Sandbox Pod using the single frozen ImageVolume layout.
type SandboxPodSpec struct {
	SandboxID               string
	TemplateImage           string
	DaemonImage             string
	UID                     int64
	GID                     int64
	DeadlineAt              time.Time
	IdleTimeoutSeconds      int
	CPURequest              resource.Quantity
	CPULimit                resource.Quantity
	MemoryRequest           resource.Quantity
	MemoryLimit             resource.Quantity
	EphemeralStorageRequest resource.Quantity
	EphemeralStorageLimit   resource.Quantity
	WorkVolumeSizeLimit     resource.Quantity
	DaemonStateSizeLimit    resource.Quantity
	// TemplateEnv holds optional non-sensitive template environment variables.
	// Any AP_* or HOME/TMPDIR key is rejected so untrusted template env cannot
	// override trusted daemon identity or mount paths.
	TemplateEnv map[string]string
}

// SandboxPodName returns the deterministic, DNS-1123 safe Pod name for sandboxID.
func SandboxPodName(sandboxID string) string {
	return "sbx-" + sandboxID
}

// SandboxSecretName returns the deterministic, DNS-1123 safe instance TLS Secret name.
func SandboxSecretName(sandboxID string) string {
	return "sbx-" + sandboxID + "-tls"
}

// SandboxOwnershipLabels returns the mandatory labels verified on every Get and cleanup.
func SandboxOwnershipLabels(sandboxID string) map[string]string {
	return map[string]string{
		LabelManagedBy:           ManagedByValue,
		"app.kubernetes.io/part-of": "agent-platform",
		"app.kubernetes.io/name":    SandboxAppName,
		LabelSandboxID:           sandboxID,
	}
}

// IsPinnedDigestImage verifies that ref pins an immutable @sha256:<64-lower-hex> digest.
func IsPinnedDigestImage(ref string) bool {
	if ref == "" || strings.ContainsAny(ref, " \t\r\n") {
		return false
	}
	idx := strings.LastIndex(ref, "@sha256:")
	if idx <= 0 {
		return false
	}
	hex := ref[idx+len("@sha256:"):]
	if len(hex) != 64 {
		return false
	}
	for i := 0; i < len(hex); i++ {
		c := hex[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// Validate checks all A2 security, pinned-digest, budget, and env invariants (fail-closed).
func (s SandboxPodSpec) Validate(now time.Time) error {
	if !daemonv1.IsValidSandboxID(s.SandboxID) {
		return errors.New("invalid sandboxId")
	}
	if !IsPinnedDigestImage(s.TemplateImage) {
		return errors.New("templateImage must be pinned by @sha256 digest")
	}
	if !IsPinnedDigestImage(s.DaemonImage) {
		return errors.New("daemonImage must be pinned by @sha256 digest")
	}
	if s.UID <= 0 || s.GID <= 0 {
		return errors.New("non-root positive numeric uid and gid are required")
	}
	if !s.DeadlineAt.After(now) {
		return errors.New("deadlineAt must be in the future")
	}
	if s.IdleTimeoutSeconds < daemonv1.MinIdleTimeoutSeconds || s.IdleTimeoutSeconds > daemonv1.MaxIdleTimeoutSeconds {
		return errors.New("idleTimeoutSeconds out of range")
	}
	for name, qty := range map[string]resource.Quantity{
		"cpuRequest":              s.CPURequest,
		"cpuLimit":                s.CPULimit,
		"memoryRequest":           s.MemoryRequest,
		"memoryLimit":             s.MemoryLimit,
		"ephemeralStorageRequest": s.EphemeralStorageRequest,
		"ephemeralStorageLimit":   s.EphemeralStorageLimit,
		"workVolumeSizeLimit":     s.WorkVolumeSizeLimit,
		"daemonStateSizeLimit":    s.DaemonStateSizeLimit,
	} {
		if qty.Sign() <= 0 {
			return fmt.Errorf("%s must be positive", name)
		}
	}
	if s.CPURequest.Cmp(s.CPULimit) > 0 || s.MemoryRequest.Cmp(s.MemoryLimit) > 0 || s.EphemeralStorageRequest.Cmp(s.EphemeralStorageLimit) > 0 {
		return errors.New("resource requests must not exceed limits")
	}
	for k, v := range s.TemplateEnv {
		if k == "" || strings.ContainsAny(k, "=\x00\r\n") || strings.ContainsRune(v, 0) {
			return fmt.Errorf("invalid template env entry %q", k)
		}
		upper := strings.ToUpper(k)
		if strings.HasPrefix(upper, "AP_") || upper == "HOME" || upper == "TMPDIR" {
			return fmt.Errorf("template env key %q is reserved", k)
		}
	}
	return nil
}

// RenderSandboxPod constructs the PSA-restricted, non-root, single-ImageVolume
// Sandbox Pod specification. No runtime fallback layout is permitted.
func RenderSandboxPod(execNamespace string, spec SandboxPodSpec, now time.Time) (*corev1.Pod, error) {
	if execNamespace == "" {
		return nil, errors.New("execution namespace is required")
	}
	if err := spec.Validate(now); err != nil {
		return nil, err
	}

	remaining := spec.DeadlineAt.Sub(now)
	activeDeadline := int64(math.Ceil(remaining.Seconds())) + sandboxActiveDeadlinePad

	env := make([]corev1.EnvVar, 0, len(spec.TemplateEnv)+6)
	for _, k := range slices.Sorted(maps.Keys(spec.TemplateEnv)) {
		env = append(env, corev1.EnvVar{Name: k, Value: spec.TemplateEnv[k]})
	}
	// Trusted identity and mount variables are appended strictly after validated template env.
	env = append(env,
		corev1.EnvVar{Name: "HOME", Value: "/home/sandbox"},
		corev1.EnvVar{Name: "TMPDIR", Value: "/tmp"},
		corev1.EnvVar{Name: daemonv1.EnvSandboxID, Value: spec.SandboxID},
		corev1.EnvVar{
			Name: daemonv1.EnvPodUID,
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"},
			},
		},
		corev1.EnvVar{Name: daemonv1.EnvDeadlineAt, Value: daemonv1.FormatTimestamp(spec.DeadlineAt)},
		corev1.EnvVar{Name: daemonv1.EnvIdleTimeoutSeconds, Value: strconv.Itoa(spec.IdleTimeoutSeconds)},
	)

	scratchLimit := resource.MustParse("256Mi")
	uid := spec.UID
	gid := spec.GID

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      SandboxPodName(spec.SandboxID),
			Namespace: execNamespace,
			Labels:    SandboxOwnershipLabels(spec.SandboxID),
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: ptr.To(false),
			EnableServiceLinks:           ptr.To(false),
			ActiveDeadlineSeconds:        ptr.To(activeDeadline),
			NodeSelector: map[string]string{
				"kubernetes.io/os":   "linux",
				"kubernetes.io/arch": "amd64",
			},
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: ptr.To(true),
				RunAsUser:    ptr.To(uid),
				RunAsGroup:   ptr.To(gid),
				FSGroup:      ptr.To(gid),
				SeccompProfile: &corev1.SeccompProfile{
					Type: corev1.SeccompProfileTypeRuntimeDefault,
				},
			},
			Containers: []corev1.Container{
				{
					Name:            "sandbox",
					Image:           spec.TemplateImage,
					ImagePullPolicy: corev1.PullIfNotPresent,
					Command:         []string{daemonv1.DaemonBinaryPath},
					WorkingDir:      daemonv1.MountWorkRoot,
					Env:             env,
					Ports: []corev1.ContainerPort{
						{
							Name:          "daemon",
							ContainerPort: daemonv1.ListenPort,
							Protocol:      corev1.ProtocolTCP,
						},
					},
					SecurityContext: &corev1.SecurityContext{
						AllowPrivilegeEscalation: ptr.To(false),
						ReadOnlyRootFilesystem:   ptr.To(true),
						Capabilities: &corev1.Capabilities{
							Drop: []corev1.Capability{"ALL"},
						},
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:              spec.CPURequest.DeepCopy(),
							corev1.ResourceMemory:           spec.MemoryRequest.DeepCopy(),
							corev1.ResourceEphemeralStorage: spec.EphemeralStorageRequest.DeepCopy(),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:              spec.CPULimit.DeepCopy(),
							corev1.ResourceMemory:           spec.MemoryLimit.DeepCopy(),
							corev1.ResourceEphemeralStorage: spec.EphemeralStorageLimit.DeepCopy(),
						},
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "daemon-bin", MountPath: daemonv1.MountDaemonBinDir, ReadOnly: true},
						{Name: "tls", MountPath: daemonv1.MountTLSDir, ReadOnly: true},
						{Name: "daemon-state", MountPath: daemonv1.MountStateDir},
						{Name: "work", MountPath: daemonv1.MountWorkRoot},
						{Name: "tmp", MountPath: "/tmp"},
						{Name: "home", MountPath: "/home/sandbox"},
					},
				},
			},
			Volumes: []corev1.Volume{
				{
					Name: "daemon-bin",
					VolumeSource: corev1.VolumeSource{
						Image: &corev1.ImageVolumeSource{
							Reference:  spec.DaemonImage,
							PullPolicy: corev1.PullIfNotPresent,
						},
					},
				},
				{
					Name: "tls",
					VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{
							SecretName:  SandboxSecretName(spec.SandboxID),
							DefaultMode: ptr.To(sandboxTLSSecretMode),
							Optional:    ptr.To(false),
						},
					},
				},
				{
					Name: "daemon-state",
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{
							SizeLimit: ptr.To(spec.DaemonStateSizeLimit.DeepCopy()),
						},
					},
				},
				{
					Name: "work",
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{
							SizeLimit: ptr.To(spec.WorkVolumeSizeLimit.DeepCopy()),
						},
					},
				},
				{
					Name: "tmp",
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{
							SizeLimit: ptr.To(scratchLimit.DeepCopy()),
						},
					},
				},
				{
					Name: "home",
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{
							SizeLimit: ptr.To(scratchLimit.DeepCopy()),
						},
					},
				},
			},
		},
	}, nil
}
