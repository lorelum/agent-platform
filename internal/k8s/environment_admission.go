package k8s

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/lorelum/agent-platform/internal/execution/environment"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"
)

var admissionLabels = map[string]string{"app.kubernetes.io/name": "ap-environment-admission"}

func admissionPod(namespace, name, image, runtimeImage string) *corev1.Pod {
	security := &corev1.SecurityContext{RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To(int64(10001)), RunAsGroup: ptr.To(int64(10001)), ReadOnlyRootFilesystem: ptr.To(true), AllowPrivilegeEscalation: ptr.To(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}, SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}
	resources := corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")}, Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("512Mi")}}
	env := []corev1.EnvVar{{Name: "HOME", Value: "/scratch"}, {Name: "PI_CODING_AGENT_DIR", Value: "/scratch/pi-agent"}, {Name: "TMPDIR", Value: "/tmp"}, {Name: "PI_OFFLINE", Value: "1"}, {Name: "PI_SKIP_VERSION_CHECK", Value: "1"}, {Name: "PI_TELEMETRY", Value: "0"}}
	mounts := []corev1.VolumeMount{{Name: "runtime", MountPath: "/rt", ReadOnly: true}, {Name: "scratch", MountPath: "/scratch"}, {Name: "tmp", MountPath: "/tmp"}}
	probe := func(n string, command []string) corev1.Container {
		return corev1.Container{Name: n, Image: image, ImagePullPolicy: corev1.PullIfNotPresent, Command: command, SecurityContext: security.DeepCopy(), Resources: *resources.DeepCopy(), Env: env, VolumeMounts: mounts}
	}
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: admissionLabels}, Spec: corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyNever, AutomountServiceAccountToken: ptr.To(false), EnableServiceLinks: ptr.To(false), ActiveDeadlineSeconds: ptr.To(int64(120)),
		NodeSelector:    map[string]string{"kubernetes.io/os": "linux", "kubernetes.io/arch": "amd64"},
		SecurityContext: &corev1.PodSecurityContext{FSGroup: ptr.To(int64(10001))},
		InitContainers: []corev1.Container{
			{Name: "runtime", Image: runtimeImage, ImagePullPolicy: corev1.PullIfNotPresent, Command: []string{"cp", "-R", "/rt/.", "/rt-out/"}, SecurityContext: security.DeepCopy(), Resources: *resources.DeepCopy(), VolumeMounts: []corev1.VolumeMount{{Name: "runtime", MountPath: "/rt-out"}}},
			probe("node-probe", []string{"/rt/bin/node", "--version"}),
			probe("pi-probe", []string{"/rt/bin/pi", "--version"}),
		}, Containers: []corev1.Container{probe("bash-probe", []string{"bash", "-c", "true"})},
		Volumes: []corev1.Volume{{Name: "runtime", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr.To(resource.MustParse("512Mi"))}}}, {Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr.To(resource.MustParse("64Mi"))}}}, {Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr.To(resource.MustParse("64Mi"))}}}},
	}}
}

// Policy grants are additive: a matching allow policy defeats a deny-all policy.
func (c *Client) requireAdmissionIsolation(ctx context.Context, namespace string) error {
	policies, err := c.clientset.NetworkingV1().NetworkPolicies(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("read admission policies: %w", err)
	}
	ingress, egress := false, false
	for _, policy := range policies.Items {
		selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.PodSelector)
		if err != nil {
			return fmt.Errorf("read admission selector: %w", err)
		}
		if !selector.Matches(labels.Set(admissionLabels)) {
			continue
		}
		types := policy.Spec.PolicyTypes
		if len(types) == 0 {
			types = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
			if len(policy.Spec.Egress) > 0 {
				types = append(types, networkingv1.PolicyTypeEgress)
			}
		}
		for _, typ := range types {
			switch typ {
			case networkingv1.PolicyTypeIngress:
				if len(policy.Spec.Ingress) > 0 {
					return &environment.AdmissionError{Code: "ENVIRONMENT_ADMISSION_UNAVAILABLE", Err: errors.New("admission ingress is not isolated")}
				}
				ingress = true
			case networkingv1.PolicyTypeEgress:
				if len(policy.Spec.Egress) > 0 {
					return &environment.AdmissionError{Code: "ENVIRONMENT_ADMISSION_UNAVAILABLE", Err: errors.New("admission egress is not isolated")}
				}
				egress = true
			}
		}
	}
	if !ingress || !egress {
		return &environment.AdmissionError{Code: "ENVIRONMENT_ADMISSION_UNAVAILABLE", Err: errors.New("admission requires ingress and egress deny-all policies")}
	}
	return nil
}

func admissionFailure(p *corev1.Pod) error {
	for _, s := range append(p.Status.InitContainerStatuses, p.Status.ContainerStatuses...) {
		failed := s.State.Terminated != nil && s.State.Terminated.ExitCode != 0
		if s.State.Waiting != nil && (s.State.Waiting.Reason == "CreateContainerError" || s.State.Waiting.Reason == "RunContainerError") {
			failed = true
		}
		if !failed {
			continue
		}
		code := "ENVIRONMENT_ADMISSION_FAILED"
		switch s.Name {
		case "node-probe":
			code = "ENVIRONMENT_RUNTIME_INCOMPATIBLE"
		case "pi-probe":
			code = "ENVIRONMENT_PI_UNAVAILABLE"
		case "bash-probe":
			code = "ENVIRONMENT_BASH_UNAVAILABLE"
		}
		return &environment.AdmissionError{Code: code, Err: fmt.Errorf("probe %s failed", s.Name)}
	}
	if p.Status.Phase == corev1.PodFailed {
		return &environment.AdmissionError{Code: "ENVIRONMENT_ADMISSION_FAILED", Err: errors.New("admission pod failed")}
	}
	return nil
}

func (c *Client) ProbeEnvironment(ctx context.Context, namespace, image, runtimeImage string) (result error) {
	ctx, cancel := context.WithTimeout(ctx, 150*time.Second)
	defer cancel()
	if err := c.requireAdmissionIsolation(ctx, namespace); err != nil {
		return err
	}
	// CP chooses a stable name before Create, so even a lost create reply is cleaned up.
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return fmt.Errorf("admission name: %w", err)
	}
	name := "ap-admit-" + hex.EncodeToString(nonce[:])
	pod := admissionPod(namespace, name, image, runtimeImage)
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		err := c.clientset.CoreV1().Pods(namespace).Delete(cleanupCtx, name, metav1.DeleteOptions{GracePeriodSeconds: ptr.To(int64(0))})
		if err != nil && !apierrors.IsNotFound(err) {
			result = errors.Join(result, fmt.Errorf("delete admission pod: %w", err))
		}
	}()
	if _, err := c.clientset.CoreV1().Pods(namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("create admission pod: %w", err)
	}
	err := wait.PollUntilContextCancel(ctx, 500*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		current, err := c.clientset.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, fmt.Errorf("read admission pod: %w", err)
		}
		if err := admissionFailure(current); err != nil {
			return false, err
		}
		if current.Status.Phase == corev1.PodSucceeded {
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		var rejected *environment.AdmissionError
		if errors.As(err, &rejected) {
			return err
		}
		code := "ENVIRONMENT_ADMISSION_FAILED"
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			code = "ENVIRONMENT_ADMISSION_TIMEOUT"
		}
		return &environment.AdmissionError{Code: code, Err: err}
	}
	return nil
}
