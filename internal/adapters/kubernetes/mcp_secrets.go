package k8s

import (
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/lorelum/agent-platform/internal/apperr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MCPSecrets shares only client/ownership plumbing with the OMP adapter.
// Source and accepted snapshots have distinct ownership and never share mutable data.
func (s *MCPSecrets) CreateMCPSecret(ctx context.Context, id string, content []byte) error {
	name, labels := mcpSecretIdentity(id, true)
	_, err := s.client.clientset.CoreV1().Secrets(s.client.namespace).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}, Type: corev1.SecretTypeOpaque, Data: mcpSecretData(content, nil)}, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("prepare initial MCP Secret: %w", err)
	}
	return nil
}

type MCPSecrets struct{ client *Client }

func NewMCPSecrets(client *Client) *MCPSecrets { return &MCPSecrets{client: client} }
func mcpSecretData(content, previous []byte) map[string][]byte {
	data := map[string][]byte{fmt.Sprintf("%x.json", sha256.Sum256(content)): content}
	if len(previous) > 0 {
		data[fmt.Sprintf("%x.json", sha256.Sum256(previous))] = previous
	}
	return data
}
func mcpSecretIdentity(id string, worker bool) (string, map[string]string) {
	if worker {
		return id + "-mcp", ompInstanceSecretLabels(id)
	}
	return id + "-source", map[string]string{LabelManagedBy: ManagedByValue, "agentplatform.io/mcp-source": id}
}
func (s *MCPSecrets) ReadMCPSecret(ctx context.Context, id string, worker bool, digest string) ([]byte, error) {
	name, labels := mcpSecretIdentity(id, worker)
	secret, err := s.client.clientset.CoreV1().Secrets(s.client.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("MCP Secret missing: %w", apperr.ErrConflict)
	}
	if err != nil {
		return nil, fmt.Errorf("read MCP Secret: %w", err)
	}
	if err := verifyOwnership("MCP Secret", name, secret.Labels, labels); err != nil {
		return nil, err
	}
	content := secret.Data[digest+".json"]
	if len(content) == 0 {
		return nil, fmt.Errorf("accepted MCP Secret version missing: %w", apperr.ErrConflict)
	}
	return content, nil
}
func (s *MCPSecrets) WriteMCPSecret(ctx context.Context, id string, worker bool, content, previous []byte) error {
	name, labels := mcpSecretIdentity(id, worker)
	secrets := s.client.clientset.CoreV1().Secrets(s.client.namespace)
	secret, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = secrets.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}, Type: corev1.SecretTypeOpaque, Data: mcpSecretData(content, previous)}, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("create MCP Secret: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("get MCP Secret for write: %w", err)
	}
	if err := verifyOwnership("MCP Secret", name, secret.Labels, labels); err != nil {
		return err
	}
	secret.Data = mcpSecretData(content, previous)
	if _, err := secrets.Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update MCP Secret: %w", err)
	}
	return nil
}
func (s *MCPSecrets) DeleteMCPSecret(ctx context.Context, id string, worker bool) error {
	name, labels := mcpSecretIdentity(id, worker)
	secrets := s.client.clientset.CoreV1().Secrets(s.client.namespace)
	secret, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get MCP Secret for deletion: %w", err)
	}
	if err := verifyOwnership("MCP Secret", name, secret.Labels, labels); err != nil {
		return err
	}
	uid, version := secret.UID, secret.ResourceVersion
	if err := secrets.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version}}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete MCP Secret: %w", err)
	}
	return nil
}
