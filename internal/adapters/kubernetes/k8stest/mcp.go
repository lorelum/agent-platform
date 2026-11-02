package k8stest

import (
	"testing"

	k8s "github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
)

func NewMCPSecrets(t *testing.T) *k8s.MCPSecrets {
	t.Helper()
	client, err := k8s.NewClientWithClientset(fake.NewClientset(), "agents")
	if err != nil {
		t.Fatal(err)
	}
	return k8s.NewMCPSecrets(client)
}
