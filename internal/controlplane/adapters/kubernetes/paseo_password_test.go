package k8s

import (
	"context"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"testing"
)

func TestPaseoPasswordsAreIndependentAndMissingRecoveryFailsClosed(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	spec := testSpec()
	refs, err := c.Provision(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	first, err := c.ReadPaseoPassword(ctx, spec.ContainerID)
	if err != nil {
		t.Fatal(err)
	}
	other := spec
	other.ContainerID = "ctr-other"
	other.SecretRefs = []environment.SecretRef{{EnvVar: "PASEO_PASSWORD", SecretName: passwordSecretName(other.ContainerID), Key: "password"}}
	if _, err := c.Provision(ctx, other); err != nil {
		t.Fatal(err)
	}
	second, err := c.ReadPaseoPassword(ctx, other.ContainerID)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("two workers share a direct password")
	}
	secret, err := cs.CoreV1().Secrets(spec.Namespace).Get(ctx, passwordSecretName(spec.ContainerID), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	secret.Labels[LabelContainerID] = "foreign"
	if _, err := cs.CoreV1().Secrets(spec.Namespace).Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	cs.ClearActions()
	if err := c.DeleteWithPVCs(ctx, refs); err == nil {
		t.Fatal("foreign direct password did not block whole purge")
	}
	assertNoRetainedWrites(t, cs)
	if err := cs.CoreV1().Secrets(spec.Namespace).Delete(ctx, passwordSecretName(spec.ContainerID), metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	cs.ClearActions()
	if _, err := c.Provision(ctx, spec); err == nil {
		t.Fatal("retained worker password was regenerated")
	}
	assertNoRetainedWrites(t, cs)
}
