// Package k8stest provides client-go-backed fixtures for cross-package tests.
package k8stest

import (
	"context"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"testing"

	k8s "github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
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
