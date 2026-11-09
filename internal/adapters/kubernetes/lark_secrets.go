package k8s

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"

	"github.com/lorelum/agent-platform/internal/assembly/connections"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Shared application Secrets have no worker owner and never enter purge inventory.
type LarkSecrets struct{ client *Client }

func NewLarkSecrets(client *Client) *LarkSecrets { return &LarkSecrets{client: client} }

var larkID = regexp.MustCompile(`^lark-[0-9a-f]{12}$`)

func larkLabels(id string) map[string]string {
	return map[string]string{LabelManagedBy: ManagedByValue, "agentplatform.io/lark-config": id}
}
func (s *LarkSecrets) read(ctx context.Context, id string) (*corev1.Secret, error) {
	if !larkID.MatchString(id) {
		return nil, fmt.Errorf("invalid Lark Secret reference")
	}
	secret, err := s.client.clientset.CoreV1().Secrets(s.client.namespace).Get(ctx, id+"-app", metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if err = verifyOwnership("Lark application Secret", secret.Name, secret.Labels, larkLabels(id)); err != nil {
		return nil, err
	}
	return secret, nil
}
func (s *LarkSecrets) LarkSecretRevision(ctx context.Context, id string) (string, error) {
	secret, err := s.read(ctx, id)
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read Lark Secret: %w", err)
	}
	if len(secret.Data["app-secret"]) == 0 {
		return "", nil
	}
	return string(secret.Data["revision"]), nil
}
func (s *LarkSecrets) WriteLarkSecret(ctx context.Context, id string, value []byte) error {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Errorf("Lark Secret revision: %w", err)
	}
	secret, err := s.read(ctx, id)
	data := map[string][]byte{"app-secret": value, "revision": []byte(hex.EncodeToString(b[:]))}
	// Reuse the existing no-replay Secret write transport, including resourceVersion.
	ctx = context.WithValue(ctx, githubSaveRequest{}, true)
	if apierrors.IsNotFound(err) {
		_, err = s.client.clientset.CoreV1().Secrets(s.client.namespace).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: id + "-app", Labels: larkLabels(id)}, Type: corev1.SecretTypeOpaque, Data: data}, metav1.CreateOptions{})
	} else if err == nil {
		secret.Data = data
		_, err = s.client.clientset.CoreV1().Secrets(s.client.namespace).Update(ctx, secret, metav1.UpdateOptions{})
	} else {
		return fmt.Errorf("inspect Lark Secret: %w", err)
	}
	if err != nil {
		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) || apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("Lark Secret save rejected: %w", err)
		}
		return fmt.Errorf("Lark Secret save unconfirmed: %w", connections.ErrSaveUnknown)
	}
	return nil
}
func (s *LarkSecrets) DeleteLarkSecret(ctx context.Context, id string) error {
	secret, err := s.read(ctx, id)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect Lark Secret: %w", err)
	}
	uid, rv := secret.UID, secret.ResourceVersion
	err = s.client.clientset.CoreV1().Secrets(s.client.namespace).Delete(ctx, secret.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete Lark Secret: %w", err)
	}
	return nil
}

// DB selection can move before the old template and terminating Pod disappear.
// Deletion checks both live references rather than adding a transition ledger.
func (s *LarkSecrets) LarkSecretReferenced(ctx context.Context, id string) (bool, error) {
	secretName := id + "-app"
	selector := metav1.ListOptions{LabelSelector: LabelManagedBy + "=" + ManagedByValue}
	deployments, err := s.client.clientset.AppsV1().Deployments(s.client.namespace).List(ctx, selector)
	if err != nil {
		return false, fmt.Errorf("read Lark deployment references: %w", err)
	}
	for i := range deployments.Items {
		volumes := deployments.Items[i].Spec.Template.Spec.Volumes
		for j := range volumes {
			if secret := volumes[j].Secret; secret != nil && secret.SecretName == secretName {
				return true, nil
			}
		}
	}
	pods, err := s.client.clientset.CoreV1().Pods(s.client.namespace).List(ctx, selector)
	if err != nil {
		return false, fmt.Errorf("read Lark Pod references: %w", err)
	}
	for i := range pods.Items {
		volumes := pods.Items[i].Spec.Volumes
		for j := range volumes {
			if secret := volumes[j].Secret; secret != nil && secret.SecretName == secretName {
				return true, nil
			}
		}
	}
	return false, nil
}
