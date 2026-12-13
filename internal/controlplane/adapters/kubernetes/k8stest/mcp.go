package k8stest

import (
	"testing"

	k8s "github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

type MCPFixture struct {
	Secrets *k8s.MCPSecrets
	cs      *fake.Clientset
}

func NewMCPSecrets(t *testing.T) *k8s.MCPSecrets {
	t.Helper()
	return NewMCPFixture(t).Secrets
}

func NewMCPFixture(t *testing.T) MCPFixture {
	t.Helper()
	cs := fake.NewClientset()
	client, err := k8s.NewClientWithClientset(cs, "agents")
	if err != nil {
		t.Fatal(err)
	}
	return MCPFixture{Secrets: k8s.NewMCPSecrets(client), cs: cs}
}

func (f MCPFixture) SourceReads(id string) int {
	reads := 0
	for _, action := range f.cs.Actions() {
		if action.Matches("get", "secrets") && action.(k8stesting.GetAction).GetName() == id+"-source" {
			reads++
		}
	}
	return reads
}
