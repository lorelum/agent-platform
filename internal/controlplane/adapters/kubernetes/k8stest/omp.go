package k8stest

import (
	"testing"

	k8s "github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
)

type OMPFixture struct {
	cs      *fake.Clientset
	Secrets *k8s.OMPSecrets
}

func NewOMPFixture(t *testing.T) OMPFixture {
	t.Helper()
	cs := fake.NewClientset()
	client, err := k8s.NewClientWithClientset(cs, "agents")
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := k8s.NewOMPSecrets(client)
	if err != nil {
		t.Fatal(err)
	}
	return OMPFixture{cs: cs, Secrets: secrets}
}

func (f OMPFixture) ClearActions() {
	f.cs.ClearActions()
}

func (f OMPFixture) AssertNoSecretWrites(t *testing.T) {
	t.Helper()
	for _, action := range f.cs.Actions() {
		if action.GetResource().Resource == "secrets" && action.GetVerb() != "get" {
			t.Fatalf("applying identical models unexpectedly called %s on Secrets", action.GetVerb())
		}
	}
}
