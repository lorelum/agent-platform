package k8s

import (
	"bytes"
	"context"
	"fmt"

	"github.com/lorelum/agent-platform/internal/controlplane/native/omp"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// OMPModelsKey is the projected instance models.yml key.
	OMPModelsKey = "models.yml"
	// OMPProfileValuesKey stores the path→credential JSON in a profile Secret.
	OMPProfileValuesKey = "values.json"
	// LabelOMPConfig marks shared profile credential Secrets. They deliberately
	// carry no container-id label, so container orphan scans never touch them.
	LabelOMPConfig = "agentplatform.io/omp-config"
)

// OMPModelsSecretName is the instance-owned active models.yml Secret.
func OMPModelsSecretName(containerID string) string { return containerID + "-omp-models" }

// OMPProfileSecretName is the shared profile credential Secret.
func OMPProfileSecretName(configID string) string { return configID + "-omp-credentials" }

// OMPSecrets stores credential values exclusively in cluster Secrets. It does not
// interpret native YAML; callers pass exact bytes or path→value maps.
type OMPSecrets struct {
	client    *Client
	namespace string
}

func NewOMPSecrets(client *Client) (*OMPSecrets, error) {
	if client == nil {
		return nil, fmt.Errorf("k8s: nil client for OMP secrets")
	}
	return &OMPSecrets{client: client, namespace: client.namespace}, nil
}

func ompInstanceSecretLabels(containerID string) map[string]string {
	return map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: containerID, LabelWorker: containerID}
}

func ompProfileSecretLabels(configID string) map[string]string {
	return map[string]string{LabelManagedBy: ManagedByValue, LabelOMPConfig: configID}
}

func (s *OMPSecrets) GetProfileSecrets(ctx context.Context, configID string) (map[string]string, error) {
	secret, err := s.client.clientset.CoreV1().Secrets(s.namespace).Get(ctx, OMPProfileSecretName(configID), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get OMP profile credentials: %w", err)
	}
	if err := verifyOwnership("omp profile secret", secret.Name, secret.Labels, ompProfileSecretLabels(configID)); err != nil {
		return nil, err
	}
	return omp.DecodeSecretValues(secret.Data[OMPProfileValuesKey])
}

func (s *OMPSecrets) PutProfileSecrets(ctx context.Context, configID string, values map[string]string) error {
	if len(values) == 0 {
		return s.DeleteProfileSecrets(ctx, configID)
	}
	encoded, err := omp.EncodeSecretValues(values)
	if err != nil {
		return err
	}
	name := OMPProfileSecretName(configID)
	secret, err := s.client.clientset.CoreV1().Secrets(s.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = s.client.clientset.CoreV1().Secrets(s.namespace).Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: ompProfileSecretLabels(configID)},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{OMPProfileValuesKey: encoded},
		}, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("create OMP profile credentials: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("get OMP profile credentials: %w", err)
	}
	if err := verifyOwnership("omp profile secret", secret.Name, secret.Labels, ompProfileSecretLabels(configID)); err != nil {
		return err
	}
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	secret.Data[OMPProfileValuesKey] = encoded
	if _, err := s.client.clientset.CoreV1().Secrets(s.namespace).Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update OMP profile credentials: %w", err)
	}
	return nil
}

func (s *OMPSecrets) DeleteProfileSecrets(ctx context.Context, configID string) error {
	name := OMPProfileSecretName(configID)
	secret, err := s.client.clientset.CoreV1().Secrets(s.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get OMP profile credentials: %w", err)
	}
	if err := verifyOwnership("omp profile secret", secret.Name, secret.Labels, ompProfileSecretLabels(configID)); err != nil {
		return err
	}
	uid, rv := secret.UID, secret.ResourceVersion
	if err := s.client.clientset.CoreV1().Secrets(s.namespace).Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete OMP profile credentials: %w", err)
	}
	return nil
}

func (s *OMPSecrets) EnsureInstanceModels(ctx context.Context, containerID string, data []byte) (bool, error) {
	name := OMPModelsSecretName(containerID)
	secret, err := s.client.clientset.CoreV1().Secrets(s.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, createErr := s.client.clientset.CoreV1().Secrets(s.namespace).Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: ompInstanceSecretLabels(containerID)},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{OMPModelsKey: data},
		}, metav1.CreateOptions{})
		if createErr == nil {
			return true, nil
		}
		if !apierrors.IsAlreadyExists(createErr) {
			return false, fmt.Errorf("create instance OMP models: %w", createErr)
		}
		secret, err = s.client.clientset.CoreV1().Secrets(s.namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, fmt.Errorf("get instance OMP models: %w", err)
		}
	}
	if err != nil {
		return false, fmt.Errorf("get instance OMP models: %w", err)
	}
	if err := verifyOwnership("omp models secret", secret.Name, secret.Labels, ompInstanceSecretLabels(containerID)); err != nil {
		return false, err
	}
	if !bytes.Equal(secret.Data[OMPModelsKey], data) {
		return false, fmt.Errorf("%w: instance models content differs from the accepted snapshot", omp.ErrSecretConflict)
	}
	return false, nil
}

func (s *OMPSecrets) WriteInstanceModels(ctx context.Context, containerID string, data []byte) error {
	name := OMPModelsSecretName(containerID)
	secret, err := s.client.clientset.CoreV1().Secrets(s.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = s.client.clientset.CoreV1().Secrets(s.namespace).Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: ompInstanceSecretLabels(containerID)},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{OMPModelsKey: data},
		}, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("create instance OMP models: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("get instance OMP models: %w", err)
	}
	if err := verifyOwnership("omp models secret", secret.Name, secret.Labels, ompInstanceSecretLabels(containerID)); err != nil {
		return err
	}
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	secret.Data[OMPModelsKey] = data
	if _, err := s.client.clientset.CoreV1().Secrets(s.namespace).Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update instance OMP models: %w", err)
	}
	return nil
}

func (s *OMPSecrets) ReadInstanceModels(ctx context.Context, containerID string) ([]byte, error) {
	name := OMPModelsSecretName(containerID)
	secret, err := s.client.clientset.CoreV1().Secrets(s.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w: %s", omp.ErrSecretMissing, name)
	}
	if err != nil {
		return nil, fmt.Errorf("get instance OMP models: %w", err)
	}
	if err := verifyOwnership("omp models secret", secret.Name, secret.Labels, ompInstanceSecretLabels(containerID)); err != nil {
		return nil, err
	}
	data := secret.Data[OMPModelsKey]
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: %s has no %s", omp.ErrSecretMissing, name, OMPModelsKey)
	}
	return data, nil
}

func (s *OMPSecrets) DeleteInstanceModels(ctx context.Context, containerID string) error {
	name := OMPModelsSecretName(containerID)
	secret, err := s.client.clientset.CoreV1().Secrets(s.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get instance OMP models: %w", err)
	}
	if err := verifyOwnership("omp models secret", secret.Name, secret.Labels, ompInstanceSecretLabels(containerID)); err != nil {
		return err
	}
	uid, rv := secret.UID, secret.ResourceVersion
	if err := s.client.clientset.CoreV1().Secrets(s.namespace).Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete instance OMP models: %w", err)
	}
	return nil
}
