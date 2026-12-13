package k8stest

import (
	"context"
	"testing"

	k8s "github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// GitHubFixture keeps client-go types inside the Kubernetes adapter boundary.
type GitHubFixture struct {
	cs          *fake.Clientset
	Secrets     *k8s.GitHubSecrets
	LarkSecrets *k8s.LarkSecrets
}

func NewGitHubFixture(t *testing.T) GitHubFixture {
	t.Helper()
	fixture, err := OpenGitHubFixture()
	if err != nil {
		t.Fatal(err)
	}
	return fixture
}

// OpenGitHubFixture supports shared service fixtures that have no testing.T.
func OpenGitHubFixture() (GitHubFixture, error) {
	cs := fake.NewClientset()
	client, err := k8s.NewClientWithClientset(cs, "agents")
	if err != nil {
		return GitHubFixture{}, err
	}
	return GitHubFixture{cs: cs, Secrets: k8s.NewGitHubSecrets(client), LarkSecrets: k8s.NewLarkSecrets(client)}, nil
}

func (f GitHubFixture) LoseUpdateResponse(entered chan<- struct{}, release <-chan struct{}) {
	f.cs.PrependReactor("update", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		close(entered)
		<-release
		secret := action.(k8stesting.UpdateAction).GetObject().(*corev1.Secret)
		if err := f.cs.Tracker().Update(corev1.SchemeGroupVersion.WithResource("secrets"), secret, "agents"); err != nil {
			return true, nil, err
		}
		return true, nil, context.DeadlineExceeded
	})
}

func (f GitHubFixture) RejectUpdates() {
	f.cs.PrependReactor("update", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		secret := action.(k8stesting.UpdateAction).GetObject().(*corev1.Secret)
		return true, nil, apierrors.NewForbidden(corev1.Resource("secrets"), secret.Name, nil)
	})
}

func (f GitHubFixture) Writes() int {
	count := 0
	for _, action := range f.cs.Actions() {
		if action.GetVerb() == "create" || action.GetVerb() == "update" {
			count++
		}
	}
	return count
}
