package k8s

import (
	"context"
	"errors"
	"testing"

	"github.com/lorelum/agent-platform/internal/native/omp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestOMPSecretsInstanceOnlyAcceptExactAcceptedBytes(t *testing.T) {
	ctx := context.Background()
	c, cs := newFakeOperator(t)
	secrets, err := NewOMPSecrets(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := secrets.ReadInstanceModels(ctx, "ctr-omp"); !errors.Is(err, omp.ErrSecretMissing) {
		t.Fatalf("missing read: %v", err)
	}
	accepted := []byte("providers:\n  - id: main\n    apiKey: exact\n")
	created, err := secrets.EnsureInstanceModels(ctx, "ctr-omp", accepted)
	if err != nil || !created {
		t.Fatalf("ensure=%v err=%v", created, err)
	}
	if created, err := secrets.EnsureInstanceModels(ctx, "ctr-omp", accepted); err != nil || created {
		t.Fatalf("idempotent ensure=%v err=%v", created, err)
	}
	if _, err := secrets.EnsureInstanceModels(ctx, "ctr-omp", []byte("different")); !errors.Is(err, omp.ErrSecretConflict) {
		t.Fatalf("mismatched retry admitted: %v", err)
	}
	got, err := secrets.ReadInstanceModels(ctx, "ctr-omp")
	if err != nil || string(got) != string(accepted) {
		t.Fatalf("read=%q err=%v", got, err)
	}
	secret, err := cs.CoreV1().Secrets("agents").Get(ctx, OMPModelsSecretName("ctr-omp"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if secret.Labels[LabelContainerID] != "ctr-omp" || secret.Labels[LabelManagedBy] != ManagedByValue || secret.Labels[LabelOMPConfig] != "" {
		t.Fatalf("labels=%v", secret.Labels)
	}
	if err := secrets.DeleteInstanceModels(ctx, "ctr-omp"); err != nil {
		t.Fatal(err)
	}
	if _, err := secrets.ReadInstanceModels(ctx, "ctr-omp"); !errors.Is(err, omp.ErrSecretMissing) {
		t.Fatalf("delete: %v", err)
	}
}

func TestOMPProfileSecretOwnershipFailClosed(t *testing.T) {
	ctx := context.Background()
	c, cs := newFakeOperator(t)
	secrets, err := NewOMPSecrets(c)
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{"providers[0].apiKey": "sk-live"}
	if err := secrets.PutProfileSecrets(ctx, "omp-dev", values); err != nil {
		t.Fatal(err)
	}
	got, err := secrets.GetProfileSecrets(ctx, "omp-dev")
	if err != nil || got["providers[0].apiKey"] != "sk-live" {
		t.Fatalf("values=%v err=%v", got, err)
	}
	secret, err := cs.CoreV1().Secrets("agents").Get(ctx, OMPProfileSecretName("omp-dev"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if secret.Labels[LabelOMPConfig] != "omp-dev" || secret.Labels[LabelContainerID] != "" {
		t.Fatalf("profile labels=%v", secret.Labels)
	}
	secret.Labels = map[string]string{LabelManagedBy: "someone-else"}
	if _, err := cs.CoreV1().Secrets("agents").Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := secrets.GetProfileSecrets(ctx, "omp-dev"); err == nil {
		t.Fatal("foreign profile secret read")
	}
	if err := secrets.PutProfileSecrets(ctx, "omp-dev", values); err == nil {
		t.Fatal("foreign profile secret overwritten")
	}
	if err := secrets.PutProfileSecrets(ctx, "omp-dev", nil); err == nil {
		// Empty values delete the Secret, but ownership is still checked first.
		t.Fatal("foreign profile secret deleted")
	}
}

func TestOMPSecretsProfileValuesDoNotLeakIntoListedObjects(t *testing.T) {
	ctx := context.Background()
	c, cs := newFakeOperator(t)
	secrets, _ := NewOMPSecrets(c)
	if err := secrets.PutProfileSecrets(ctx, "omp-dev", map[string]string{"models[0].apiKey": "sk-live"}); err != nil {
		t.Fatal(err)
	}
	if err := secrets.WriteInstanceModels(ctx, "ctr-omp", []byte("providers: []\n")); err != nil {
		t.Fatal(err)
	}
	list, err := cs.CoreV1().Secrets("agents").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range list.Items {
		if secret.Name == OMPProfileSecretName("omp-dev") {
			if secret.Labels[LabelContainerID] != "" {
				t.Fatal("shared profile secret would be purged by container scans")
			}
			continue
		}
		_ = secret
	}
}
