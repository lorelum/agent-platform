package k8s

import (
	"context"
	"errors"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/execution/environment"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"
)

func denyAdmissionPolicy() *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "deny-all", Namespace: "admission"}, Spec: networkingv1.NetworkPolicySpec{PodSelector: metav1.LabelSelector{}, PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}}}
}

func TestAdmissionPodIsolationAndCleanup(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := t.Context()
	if _, err := cs.NetworkingV1().NetworkPolicies("admission").Create(ctx, denyAdmissionPolicy(), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	cs.PrependReactor("create", "pods", func(a ktesting.Action) (bool, runtime.Object, error) {
		pod := a.(ktesting.CreateAction).GetObject().(*corev1.Pod)
		if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken || len(pod.Spec.ImagePullSecrets) != 0 || pod.Spec.HostNetwork || pod.Spec.HostPID {
			t.Fatalf("credentials/host access: %+v", pod.Spec)
		}
		if *pod.Spec.ActiveDeadlineSeconds != 120 || pod.Spec.NodeSelector["kubernetes.io/arch"] != "amd64" {
			t.Fatal("deadline/platform missing")
		}
		if v := pod.Spec.Volumes[0]; v.Name != "runtime" || v.Image == nil || v.Image.Reference != "runtime@sha256:test" || v.Image.PullPolicy != corev1.PullIfNotPresent {
			t.Fatalf("runtime image volume: %+v", v)
		}
		for _, vol := range pod.Spec.Volumes[1:] {
			if vol.EmptyDir == nil || vol.EmptyDir.SizeLimit == nil {
				t.Fatalf("credential or unbounded volume: %+v", vol)
			}
		}
		all := append(pod.Spec.InitContainers, pod.Spec.Containers...)
		for _, container := range all {
			sc := container.SecurityContext
			if sc == nil || !*sc.RunAsNonRoot || *sc.RunAsUser == 0 || *sc.AllowPrivilegeEscalation || !*sc.ReadOnlyRootFilesystem || len(sc.Capabilities.Add) > 0 || sc.Capabilities.Drop[0] != "ALL" || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
				t.Fatalf("unsafe container: %+v", container)
			}
			if len(container.Resources.Limits) != 2 {
				t.Fatal("resource limits missing")
			}
			if m := container.VolumeMounts[0]; m.Name != "runtime" || m.MountPath != "/rt" || m.SubPath != "rt" || !m.ReadOnly {
				t.Fatalf("%s must probe the read-only runtime mount: %+v", container.Name, m)
			}
		}
		if len(all) != 3 || all[0].Image != "env@sha256:test" || all[0].Command[0] != "/rt/bin/node" || all[1].Command[0] != "/rt/bin/pi" || all[2].Command[0] != "bash" {
			t.Fatalf("probe commands: %+v", all)
		}
		pod.Status.Phase = corev1.PodSucceeded
		return false, nil, nil
	})
	if err := c.ProbeEnvironment(ctx, "admission", "env@sha256:test", "runtime@sha256:test"); err != nil {
		t.Fatal(err)
	}
	pods, err := cs.CoreV1().Pods("admission").List(ctx, metav1.ListOptions{})
	if err != nil || len(pods.Items) != 0 {
		t.Fatalf("pod not deleted: %+v %v", pods, err)
	}
}

func TestAdmissionRefusesMissingOrOverriddenDenyPolicy(t *testing.T) {
	for _, mode := range []string{"missing", "allow-egress", "allow-ingress"} {
		t.Run(mode, func(t *testing.T) {
			c, cs := newFakeOperator(t)
			if mode != "missing" {
				_, err := cs.NetworkingV1().NetworkPolicies("admission").Create(t.Context(), denyAdmissionPolicy(), metav1.CreateOptions{})
				if err != nil {
					t.Fatal(err)
				}
				policy := denyAdmissionPolicy()
				policy.Name = "allow"
				if mode == "allow-egress" {
					policy.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{}}
				} else {
					policy.Spec.Ingress = []networkingv1.NetworkPolicyIngressRule{{}}
				}
				if _, err := cs.NetworkingV1().NetworkPolicies("admission").Create(t.Context(), policy, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			err := c.ProbeEnvironment(t.Context(), "admission", "env", "runtime")
			var rejected *environment.AdmissionError
			if !errors.As(err, &rejected) || rejected.Code != "ENVIRONMENT_ADMISSION_UNAVAILABLE" {
				t.Fatalf("isolation accepted: %v", err)
			}
			for _, a := range cs.Actions() {
				if a.GetVerb() == "create" && a.GetResource().Resource == "pods" {
					t.Fatal("created pod without isolation")
				}
			}
		})
	}
}

func TestAdmissionFailedProbesAreDistinctAndDeleted(t *testing.T) {
	for container, code := range map[string]string{"node-probe": "ENVIRONMENT_RUNTIME_INCOMPATIBLE", "pi-probe": "ENVIRONMENT_PI_UNAVAILABLE", "bash-probe": "ENVIRONMENT_BASH_UNAVAILABLE"} {
		t.Run(container, func(t *testing.T) {
			c, cs := newFakeOperator(t)
			if _, err := cs.NetworkingV1().NetworkPolicies("admission").Create(t.Context(), denyAdmissionPolicy(), metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			cs.PrependReactor("create", "pods", func(a ktesting.Action) (bool, runtime.Object, error) {
				p := a.(ktesting.CreateAction).GetObject().(*corev1.Pod)
				p.Status.Phase = corev1.PodFailed
				p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: container, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CreateContainerError"}}}}
				return false, nil, nil
			})
			err := c.ProbeEnvironment(t.Context(), "admission", "env", "runtime")
			var rejected *environment.AdmissionError
			if !errors.As(err, &rejected) || rejected.Code != code {
				t.Fatalf("failure classification: %v", err)
			}
			pods, _ := cs.CoreV1().Pods("admission").List(t.Context(), metav1.ListOptions{})
			if len(pods.Items) != 0 {
				t.Fatal("failed probe not deleted")
			}
		})
	}
}

func TestAdmissionLostCreateReplyStillDeletesPod(t *testing.T) {
	c, cs := newFakeOperator(t)
	if _, err := cs.NetworkingV1().NetworkPolicies("admission").Create(t.Context(), denyAdmissionPolicy(), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	cs.PrependReactor("create", "pods", func(a ktesting.Action) (bool, runtime.Object, error) {
		p := a.(ktesting.CreateAction).GetObject().(*corev1.Pod)
		if err := cs.Tracker().Create(corev1.SchemeGroupVersion.WithResource("pods"), p, "admission"); err != nil {
			t.Fatal(err)
		}
		return true, nil, errors.New("lost reply")
	})
	if err := c.ProbeEnvironment(t.Context(), "admission", "env", "runtime"); err == nil {
		t.Fatal("lost reply accepted")
	}
	pods, _ := cs.CoreV1().Pods("admission").List(t.Context(), metav1.ListOptions{})
	if len(pods.Items) != 0 {
		t.Fatal("lost reply leaked pod")
	}
}
func TestAdmissionCanceledWaitDeletesPod(t *testing.T) {
	c, cs := newFakeOperator(t)
	if _, err := cs.NetworkingV1().NetworkPolicies("admission").Create(t.Context(), denyAdmissionPolicy(), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cs.PrependReactor("create", "pods", func(a ktesting.Action) (bool, runtime.Object, error) { cancel(); return false, nil, nil })
	if err := c.ProbeEnvironment(ctx, "admission", "env", "runtime"); err == nil {
		t.Fatal("canceled admission passed")
	}
	pods, _ := cs.CoreV1().Pods("admission").List(t.Context(), metav1.ListOptions{})
	if len(pods.Items) != 0 {
		t.Fatal("canceled admission leaked pod")
	}
}
