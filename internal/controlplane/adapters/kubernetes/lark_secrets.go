package k8s

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/lorelum/agent-platform/internal/controlplane/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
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
func (s *LarkSecrets) HasLarkSecret(ctx context.Context, id string) (bool, error) {
	secret, err := s.read(ctx, id)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read Lark Secret: %w", err)
	}
	return len(secret.Data["app-secret"]) > 0, nil
}
func (s *LarkSecrets) WriteLarkSecret(ctx context.Context, id string, value []byte) error {
	secret, err := s.read(ctx, id)
	data := map[string][]byte{"app-secret": value}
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

func (s *LarkSecrets) deliveryData(ctx context.Context, config connections.LarkConfig) (map[string][]byte, string, error) {
	var value []byte
	if config.ID != "" {
		source, err := s.read(ctx, config.ID)
		if err != nil {
			return nil, "", fmt.Errorf("read Lark delivery source: %w", err)
		}
		value = source.Data["app-secret"]
		if len(value) == 0 {
			return nil, "", fmt.Errorf("Lark delivery source has no credential: %w", environment.ErrIncomplete)
		}
	}
	selection := struct {
		ConfigID string `json:"configId"`
		AppID    string `json:"appId"`
		Brand    string `json:"brand"`
		Revision string `json:"revision"`
	}{ConfigID: config.ID, AppID: config.AppID, Brand: config.Brand}
	identity, err := json.Marshal(selection)
	if err != nil {
		return nil, "", fmt.Errorf("encode Lark identity: %w", err)
	}
	hash := sha256.New()
	hash.Write(identity)
	hash.Write([]byte{0})
	hash.Write(value)
	selection.Revision = fmt.Sprintf("%x", hash.Sum(nil))
	encoded, err := json.Marshal(selection)
	if err != nil {
		return nil, "", fmt.Errorf("encode Lark delivery: %w", err)
	}
	return map[string][]byte{"selection.json": encoded, "app-secret": value}, selection.Revision, nil
}

func (s *LarkSecrets) LarkRevision(ctx context.Context, config connections.LarkConfig) (string, error) {
	_, revision, err := s.deliveryData(ctx, config)
	return revision, err
}

func (s *LarkSecrets) ProjectLark(ctx context.Context, worker string, config connections.LarkConfig) (connections.LarkProjection, error) {
	var projection connections.LarkProjection
	if !dns1035LabelRe.MatchString(worker) {
		return projection, fmt.Errorf("invalid Lark worker identity: %w", environment.ErrInvalidSpec)
	}
	data, revision, err := s.deliveryData(ctx, config)
	if err != nil {
		return projection, err
	}
	name, labels := worker+"-lark", ompInstanceSecretLabels(worker)
	secrets := s.client.clientset.CoreV1().Secrets(s.client.namespace)
	secret, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = secrets.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}, Type: corev1.SecretTypeOpaque, Data: data}, metav1.CreateOptions{})
	} else if err == nil {
		if err = verifyOwnership("Lark worker delivery", name, secret.Labels, labels); err != nil {
			return projection, err
		}
		if len(secret.Data) == len(data) && bytes.Equal(secret.Data["selection.json"], data["selection.json"]) && bytes.Equal(secret.Data["app-secret"], data["app-secret"]) {
			return connections.LarkProjection{Revision: revision}, nil
		}
		secret.Data = data
		_, err = secrets.Update(ctx, secret, metav1.UpdateOptions{})
	}
	if err != nil {
		return projection, fmt.Errorf("write Lark worker delivery: %w", err)
	}
	projection.Revision = revision
	projection.RefreshForbidden = s.client.refreshProjection(ctx, labels)
	return projection, nil
}
