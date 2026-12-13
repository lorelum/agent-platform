package k8s

import (
	"context"
	"fmt"

	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// WebhookSecret reads only the rule-derived Secret in the Worker namespace.
// Operations owns the Secret value and rotation; the API has no setter.
func (c *Client) WebhookSecret(ctx context.Context, owner, id string) ([]byte, error) {
	name := agentrun.WebhookSecretName(id)
	secret, err := c.clientset.CoreV1().Secrets(c.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, apperr.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read webhook Secret: %w", err)
	}
	if err := verifyOwnership("webhook secret", name, secret.Labels, map[string]string{
		LabelManagedBy: ManagedByValue, "agentplatform.io/event-rule": id, "agentplatform.io/owner": owner,
	}); err != nil {
		return nil, err
	}
	key := secret.Data["hmac-key"]
	if len(key) < 32 {
		return nil, fmt.Errorf("webhook Secret must contain at least 32 key bytes: %w", apperr.ErrInvalid)
	}
	return key, nil
}
