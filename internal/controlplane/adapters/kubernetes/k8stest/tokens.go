// Package k8stest provides client-go-backed fixtures for cross-package tests.
package k8stest

import (
	"context"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"testing"

	k8s "github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// TokenFixture 以官方 fake clientset 装配真实 k8s.Client 与 IPCTokenSource：
// owned Secret 的 GET/CREATE/DELETE 与存在性全部由 fake 对象跟踪器裁决。
// Watch 由受控 watcher 承接（不产生事件、不模拟轮换）；fake 的 watch 不随 ctx
// 取消结束，清理时 Stop 以收尾 IPCTokenSource 的观察协程。
type TokenFixture struct {
	cs     *fake.Clientset
	Client *k8s.Client
	Source *k8s.IPCTokenSource
}

func NewTokenFixture(t *testing.T) TokenFixture {
	t.Helper()
	cs := fake.NewSimpleClientset()
	watcher := watch.NewFake()
	cs.PrependWatchReactor("secrets", func(k8stesting.Action) (bool, watch.Interface, error) {
		return true, watcher, nil
	})
	t.Cleanup(watcher.Stop)
	client, err := k8s.NewClientWithClientset(cs, "agents")
	if err != nil {
		t.Fatal(err)
	}
	source, err := k8s.NewIPCTokenSource(client)
	if err != nil {
		t.Fatal(err)
	}
	return TokenFixture{cs: cs, Client: client, Source: source}
}

func (f TokenFixture) Exists(t *testing.T, id string) bool {
	t.Helper()
	_, err := f.cs.CoreV1().Secrets("agents").Get(context.Background(), environment.IPCSecretName(id), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

// The fake client has no controllers. Supply the owner chain used by ObserveResident.
func (f TokenFixture) AddResidentPod(t *testing.T, refs environment.ObjectRefs, terminating bool) {
	t.Helper()
	ctx := t.Context()
	deps := f.cs.AppsV1().Deployments(refs.Namespace)
	dep, err := deps.Get(ctx, refs.Deployment, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dep.UID = "deployment"
	if _, err := deps.Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	controller := true
	sets := f.cs.AppsV1().ReplicaSets(refs.Namespace)
	set := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "resident-rs", UID: "rs", Labels: dep.Labels,
		OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", UID: dep.UID, Controller: &controller}}}}
	if _, err := sets.Create(ctx, set, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sets.Delete(context.Background(), set.Name, metav1.DeleteOptions{}); err != nil {
			t.Error(err)
		}
	})
	pods := f.cs.CoreV1().Pods(refs.Namespace)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "resident-pod", UID: "pod", Labels: dep.Labels,
		OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", UID: set.UID, Controller: &controller}}}, Spec: dep.Spec.Template.Spec}
	if terminating {
		now := metav1.Now()
		pod.DeletionTimestamp = &now
	}
	if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := pods.Delete(context.Background(), pod.Name, metav1.DeleteOptions{}); err != nil {
			t.Error(err)
		}
	})
}

// DisruptRetainedResource restores the live fixture after each admission attempt.
func (f TokenFixture) DisruptRetainedResource(t *testing.T, refs environment.ObjectRefs, fault string) {
	t.Helper()
	ctx := t.Context()
	if fault == "missing-identity" {
		secrets := f.cs.CoreV1().Secrets(refs.Namespace)
		secret, err := secrets.Get(ctx, refs.IdentitySecret, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := secrets.Delete(ctx, secret.Name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := secrets.Create(context.Background(), secret, metav1.CreateOptions{}); err != nil {
				t.Error(err)
			}
		})
		return
	}
	claims := f.cs.CoreV1().PersistentVolumeClaims(refs.Namespace)
	claim, err := claims.Get(ctx, refs.VolumeClaims["workspace"], metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	switch fault {
	case "missing-volume":
		if err := claims.Delete(ctx, claim.Name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := claims.Create(context.Background(), claim, metav1.CreateOptions{}); err != nil {
				t.Error(err)
			}
		})
	case "foreign-volume":
		foreign := claim.DeepCopy()
		foreign.Labels[k8s.LabelContainerID] = "other"
		if _, err := claims.Update(ctx, foreign, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := claims.Update(context.Background(), claim, metav1.UpdateOptions{}); err != nil {
				t.Error(err)
			}
		})
	default:
		t.Fatalf("unknown resource fault: %s", fault)
	}
}

func (f TokenFixture) AssertNoMutations(t *testing.T) {
	t.Helper()
	for _, action := range f.cs.Actions() {
		switch action.GetVerb() {
		case "get", "list", "watch":
		default:
			t.Fatalf("unexpected cluster mutation: %v", action)
		}
	}
}
