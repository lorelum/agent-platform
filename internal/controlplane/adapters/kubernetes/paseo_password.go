package k8s

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func passwordSecretName(id string) string { return id + "-paseo-password" }

func (c *Client) ReadPaseoPassword(ctx context.Context, id string) (string, error) {
	password, _, err := c.readPaseoPasswordGeneration(ctx, id)
	return password, err
}

// ReadPaseoPasswordGeneration reads the credential and its immutable Secret UID
// from one API result on the foreground admission budget so a replacement cannot
// renew a previous authorization.
func (c *Client) ReadPaseoPasswordGeneration(ctx context.Context, id string) (string, string, error) {
	return c.bridgeAdmissionReader().readPaseoPasswordGeneration(ctx, id)
}

// ReadPaseoHistoryPasswordGeneration validates the password Secret and returns
// only its immutable UID for Custom conversation history and long-poll rechecks
// on the background bridge budget.
func (c *Client) ReadPaseoHistoryPasswordGeneration(ctx context.Context, id string) (string, error) {
	_, uid, err := c.bridgeReader().readPaseoPasswordGeneration(ctx, id)
	return uid, err
}

func (c *Client) readPaseoPasswordGeneration(ctx context.Context, id string) (string, string, error) {
	name := passwordSecretName(id)
	secret, err := c.clientset.CoreV1().Secrets(c.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", "", fmt.Errorf("%w: Paseo password Secret missing; explicit migration/recovery required", environment.ErrObjectNotFound)
	}
	if err != nil {
		return "", "", workerCheckFailure("password_secret", err)
	}
	password, err := paseoPasswordFromSecret(id, secret)
	return password, string(secret.UID), err
}

func paseoPasswordFromSecret(id string, secret *corev1.Secret) (string, error) {
	if err := verifyOwnership("Paseo password Secret", secret.Name, secret.Labels, map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: id}); err != nil {
		return "", err
	}
	value := secret.Data["password"]
	decoded, err := base64.RawURLEncoding.DecodeString(string(value))
	if err != nil || len(decoded) != 32 || secret.Immutable == nil || !*secret.Immutable {
		return "", fmt.Errorf("%w: invalid immutable Paseo password Secret", environment.ErrSpecDrift)
	}
	return string(value), nil
}

func validatePaseoPasswordRef(dep *appsv1.Deployment, id string) error {
	for _, container := range dep.Spec.Template.Spec.Containers {
		count := 0
		for _, env := range container.Env {
			if env.Name != "PASEO_PASSWORD" {
				continue
			}
			count++
			if env.Value != "" || env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil {
				return fmt.Errorf("%w: independent Paseo password migration required", environment.ErrSpecDrift)
			}
			ref := env.ValueFrom.SecretKeyRef
			if ref.Name != passwordSecretName(id) || ref.Key != "password" || (ref.Optional != nil && *ref.Optional) {
				return fmt.Errorf("%w: independent Paseo password migration required", environment.ErrSpecDrift)
			}
		}
		if count != 1 {
			return fmt.Errorf("%w: independent Paseo password required", environment.ErrSpecDrift)
		}
	}
	return nil
}

func (c *Client) provisionPaseoPassword(ctx context.Context, spec environment.WorkerSpec, bundle *renderedBundle) error {
	dep, err := c.clientset.AppsV1().Deployments(c.namespace).Get(ctx, bundle.Deployment.Name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err != nil {
		dep = nil
	}
	if dep != nil {
		if err := verifyOwnership("deployment", dep.Name, dep.Labels, bundle.Deployment.Labels); err != nil {
			return err
		}
	}
	if _, err := c.ReadPaseoPassword(ctx, spec.ContainerID); err == nil {
		if dep != nil {
			return validatePaseoPasswordRef(dep, spec.ContainerID)
		}
		return nil
	} else if !apierrors.IsNotFound(err) && !errors.Is(err, environment.ErrObjectNotFound) {
		return err
	}
	if spec.ExistingRefs != nil {
		return fmt.Errorf("%w: retained Paseo password missing", environment.ErrObjectNotFound)
	}
	if dep != nil {
		return fmt.Errorf("%w: retained worker needs explicit password migration", environment.ErrSpecDrift)
	}
	for _, pvc := range bundle.PVCs {
		if _, err := c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).Get(ctx, pvc.Name, metav1.GetOptions{}); err == nil {
			return fmt.Errorf("%w: retained data has no Paseo password", environment.ErrObjectNotFound)
		} else if !apierrors.IsNotFound(err) {
			return err
		}
	}
	if _, err := c.clientset.CoreV1().Secrets(c.namespace).Get(ctx, environment.PaseoIdentitySecretName(spec.ContainerID), metav1.GetOptions{}); err == nil {
		return fmt.Errorf("%w: retained identity has no direct password", environment.ErrObjectNotFound)
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Errorf("generate Paseo password: %w", err)
	}
	immutable := true
	created, err := c.clientset.CoreV1().Secrets(c.namespace).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: passwordSecretName(spec.ContainerID), Labels: map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: spec.ContainerID}}, Type: corev1.SecretTypeOpaque, Immutable: &immutable, Data: map[string][]byte{"password": []byte(base64.RawURLEncoding.EncodeToString(raw[:]))}}, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		_, err = c.ReadPaseoPassword(ctx, spec.ContainerID)
		return err
	}
	if err != nil {
		return fmt.Errorf("create Paseo password Secret: %w", err)
	}
	_, err = paseoPasswordFromSecret(spec.ContainerID, created)
	return err
}
