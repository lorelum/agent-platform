package k8s

import (
	"errors"
	"fmt"
	"math"
	"net/netip"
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
	LabelSandboxCreationID   = "ap.sandbox/creation-id"
	LabelSandboxNetwork      = "ap.sandbox/network"
	SandboxAppName           = "ap-sandbox"
	sandboxActiveDeadlinePad = 60 // seconds backstop above deadlineAt
	sandboxTLSSecretMode     = int32(0440)
)

// SandboxPodSpec defines project-owned (k8s-type-free) inputs for rendering a
// Sandbox Pod using the single frozen ImageVolume layout.
type SandboxPodSpec struct {
	SandboxID                  string
	CreationID                 string
	Network                    string
	GatewayClusterIP           string
	TemplateImage              string
	DaemonImage                string
	UID                        int64
	GID                        int64
	DeadlineAt                 time.Time
	IdleTimeoutSeconds         int
	CPURequestMillis           int64
	CPULimitMillis             int64
	MemoryRequestMiB           int64
	MemoryLimitMiB             int64
	EphemeralStorageRequestMiB int64
	EphemeralStorageLimitMiB   int64
	WorkVolumeMiB              int64
	DaemonStateMiB             int64
	// TemplateEnv holds optional non-sensitive template environment variables.
	// Any AP_* or HOME/TMPDIR key is rejected so untrusted template env cannot
	// override trusted daemon identity or mount paths.
	TemplateEnv map[string]string
}

// SandboxPodName returns the deterministic, DNS-1123 safe Pod name for sandboxID.
func SandboxPodName(sandboxID string) string { return "sbx-" + sandboxID }

// SandboxSecretName returns the deterministic, DNS-1123 safe instance TLS Secret name.
func SandboxSecretName(sandboxID string) string { return "sbx-" + sandboxID + "-tls" }

// SandboxOwnershipLabels returns the mandatory labels verified on every Get and cleanup.
func SandboxOwnershipLabels(sandboxID string) map[string]string {
	return map[string]string{
		LabelManagedBy:              ManagedByValue,
		"app.kubernetes.io/part-of": "agent-platform",
		"app.kubernetes.io/name":    SandboxAppName,
		LabelSandboxID:              sandboxID,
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

// IsValidSandboxCreationID verifies a persisted per-attempt creation token
// attached to Secret/Pod labels for ownership proof when UID is unknown.
func IsValidSandboxCreationID(v string) bool {
	if len(v) < 16 || len(v) > 64 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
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
	if s.CreationID != "" && !IsValidSandboxCreationID(s.CreationID) {
		return errors.New("invalid sandbox creationId")
	}
	network := s.Network
	if network == "" {
		network = daemonv1.NetworkNone
	}
	if !daemonv1.IsValidNetwork(network) {
		return errors.New("invalid sandbox network mode")
	}
	if !daemonv1.NetworkRequiresGateway(network) {
		if s.GatewayClusterIP != "" {
			return errors.New("gatewayClusterIP must be empty when network does not require gateway")
		}
	} else {
		if s.GatewayClusterIP == "" || strings.TrimSpace(s.GatewayClusterIP) != s.GatewayClusterIP {
			return errors.New("valid gatewayClusterIP is required for gateway-enabled network modes")
		}
		addr, err := netip.ParseAddr(s.GatewayClusterIP)
		if err != nil || addr.Zone() != "" || addr.IsUnspecified() || addr.IsLoopback() || addr.IsMulticast() {
			return errors.New("invalid gatewayClusterIP literal")
		}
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
	for name, val := range map[string]int64{
		"cpuRequestMillis":           s.CPURequestMillis,
		"cpuLimitMillis":             s.CPULimitMillis,
		"memoryRequestMiB":           s.MemoryRequestMiB,
		"memoryLimitMiB":             s.MemoryLimitMiB,
		"ephemeralStorageRequestMiB": s.EphemeralStorageRequestMiB,
		"ephemeralStorageLimitMiB":   s.EphemeralStorageLimitMiB,
		"workVolumeMiB":              s.WorkVolumeMiB,
		"daemonStateMiB":             s.DaemonStateMiB,
	} {
		if val <= 0 {
			return fmt.Errorf("%s must be positive", name)
		}
	}
	if s.CPURequestMillis > s.CPULimitMillis || s.MemoryRequestMiB > s.MemoryLimitMiB || s.EphemeralStorageRequestMiB > s.EphemeralStorageLimitMiB {
		return errors.New("resource requests must not exceed limits")
	}
	if err := daemonv1.ValidateExecEnv(s.TemplateEnv); err != nil {
		return fmt.Errorf("invalid template env: %w", err)
	}
	return nil
}

func mibQuantity(mib int64) resource.Quantity {
	return *resource.NewQuantity(mib<<20, resource.BinarySI)
}

func renderSandboxPod(execNamespace string, spec SandboxPodSpec, now time.Time) (*corev1.Pod, error) {
	if execNamespace == "" {
		return nil, errors.New("execution namespace is required")
	}
	if err := spec.Validate(now); err != nil {
		return nil, err
	}

	network := spec.Network
	if network == "" {
		network = daemonv1.NetworkNone
	}
	remaining := spec.DeadlineAt.Sub(now)
	activeDeadline := int64(math.Ceil(remaining.Seconds())) + sandboxActiveDeadlinePad

	env := make([]corev1.EnvVar, 0, 8)
	env = append(env,
		corev1.EnvVar{Name: "HOME", Value: daemonv1.DefaultBaseHome},
		corev1.EnvVar{Name: "TMPDIR", Value: daemonv1.DefaultBaseTmpDir},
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
	if network != daemonv1.NetworkNone {
		env = append(env, corev1.EnvVar{Name: daemonv1.EnvNetwork, Value: network})
	}
	if len(spec.TemplateEnv) > 0 {
		encodedEnv, err := daemonv1.EncodeTemplateEnvB64(spec.TemplateEnv)
		if err != nil {
			return nil, fmt.Errorf("encode template env: %w", err)
		}
		env = append(env, corev1.EnvVar{Name: daemonv1.EnvTemplateEnvB64, Value: encodedEnv})
	}

	scratchLimit := mibQuantity(256)
	workLimit := mibQuantity(spec.WorkVolumeMiB)
	daemonStateLimit := mibQuantity(spec.DaemonStateMiB)
	uid := spec.UID
	gid := spec.GID

	labels := SandboxOwnershipLabels(spec.SandboxID)
	labels[LabelSandboxNetwork] = network
	if spec.CreationID != "" {
		labels[LabelSandboxCreationID] = spec.CreationID
	}

	var hostAliases []corev1.HostAlias
	if daemonv1.NetworkRequiresGateway(network) {
		hostAliases = []corev1.HostAlias{
			{
				IP:        spec.GatewayClusterIP,
				Hostnames: []string{daemonv1.GatewayExecHostname},
			},
		}
	}

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      SandboxPodName(spec.SandboxID),
			Namespace: execNamespace,
			Labels:    labels,
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: ptr.To(false),
			EnableServiceLinks:           ptr.To(false),
			ActiveDeadlineSeconds:        ptr.To(activeDeadline),
			HostAliases:                  hostAliases,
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
							corev1.ResourceCPU:              *resource.NewMilliQuantity(spec.CPURequestMillis, resource.DecimalSI),
							corev1.ResourceMemory:           mibQuantity(spec.MemoryRequestMiB),
							corev1.ResourceEphemeralStorage: mibQuantity(spec.EphemeralStorageRequestMiB),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:              *resource.NewMilliQuantity(spec.CPULimitMillis, resource.DecimalSI),
							corev1.ResourceMemory:           mibQuantity(spec.MemoryLimitMiB),
							corev1.ResourceEphemeralStorage: mibQuantity(spec.EphemeralStorageLimitMiB),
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
							// Strict whitelist: NEVER project gateway-token or any other key into /run/ap-tls/.
							Items: []corev1.KeyToPath{
								{Key: daemonv1.TLSCertFile, Path: daemonv1.TLSCertFile},
								{Key: daemonv1.TLSKeyFile, Path: daemonv1.TLSKeyFile},
								{Key: daemonv1.TLSClientCAFile, Path: daemonv1.TLSClientCAFile},
							},
						},
					},
				},
				{
					Name: "daemon-state",
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &daemonStateLimit},
					},
				},
				{
					Name: "work",
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &workLimit},
					},
				},
				{
					Name: "tmp",
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &scratchLimit},
					},
				},
				{
					Name: "home",
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &scratchLimit},
					},
				},
			},
		},
	}, nil
}
