package k8s_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	githubadapter "github.com/lorelum/agent-platform/internal/controlplane/adapters/github"
	k8s "github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
	storage "github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestLegacyPATSecretRetiredWithoutAuthorizingMigratedAccount(t *testing.T) {
	ctx := context.Background()
	id := "github-000000000001"
	legacy := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: id + "-pat", Namespace: "agents", Labels: map[string]string{k8s.LabelManagedBy: k8s.ManagedByValue, "agentplatform.io/github-config": id}}, Data: map[string][]byte{"token": []byte("synthetic-retired")}}
	unrelated := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "unrelated-pat", Namespace: "agents"}, Data: map[string][]byte{"token": []byte("synthetic-unrelated")}}
	client := fake.NewClientset(legacy, unrelated)
	operator, err := k8s.NewClientWithClientset(client, "agents")
	if err != nil {
		t.Fatal(err)
	}
	secrets := k8s.NewGitHubSecrets(operator)
	store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "github.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	config := connections.GitHubConfig{ID: id, Name: "migrated", AccountID: 123, Login: "same-account", SecretName: id + "-oauth"}
	if err := store.CreateGitHubConfig(ctx, config); err != nil {
		t.Fatal(err)
	}
	service := connections.New(store, secrets, githubadapter.NewAccountChecker())
	// Before cleanup, legacy storage must already be unreadable as OAuth.
	if _, err := service.Resolve(ctx, id); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("legacy PAT selected as OAuth", err)
	}
	if err := secrets.RetireGitHubPATs(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CoreV1().Secrets("agents").Get(ctx, legacy.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatal("owned legacy Secret survived", err)
	}
	if _, err := client.CoreV1().Secrets("agents").Get(ctx, unrelated.Name, metav1.GetOptions{}); err != nil {
		t.Fatal("unrelated Secret deleted", err)
	}
	items, err := service.List(ctx)
	if err != nil || len(items) != 1 || items[0].CredentialAvailable || items[0].AccountID != 123 {
		t.Fatal("migration advertised authorization or lost identity", items, err)
	}
	if err := secrets.WriteGitHubToken(ctx, id, []byte("synthetic-oauth")); err != nil {
		t.Fatal(err)
	}
	if err := secrets.RetireGitHubPATs(ctx); err != nil {
		t.Fatal(err)
	}
	if token, err := secrets.ReadGitHubToken(ctx, id); err != nil || string(token) != "synthetic-oauth" {
		t.Fatal("repeated cutover deleted OAuth", err)
	}
}
