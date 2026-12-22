package k8s

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/native/paseo"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const paseoIdentityVolume = "paseo-identity"
const paseoServerIDKey = "server-id"

// ReadPaseoServerID reads the stable client identity on the foreground admission
// budget without returning the relay key.
func (c *Client) ReadPaseoServerID(ctx context.Context, id string) (string, error) {
	name := environment.PaseoIdentitySecretName(id)
	secret, err := c.bridgeAdmissionReader().clientset.CoreV1().Secrets(c.namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", workerCheckFailure("server_identity", err)
	}
	if err := verifyOwnership("Paseo identity Secret", name, secret.Labels, map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: id}); err != nil {
		return "", err
	}
	if secret.Immutable == nil || !*secret.Immutable {
		return "", fmt.Errorf("Paseo identity Secret is mutable: %w", environment.ErrSpecDrift)
	}
	return paseoServerID(secret)
}

func paseoServerID(secret *corev1.Secret) (string, error) {
	value := string(secret.Data[paseoServerIDKey])
	raw, ok := strings.CutPrefix(value, "srv_")
	data, decodeErr := base64.RawURLEncoding.Strict().DecodeString(raw)
	if !ok || decodeErr != nil || len(data) != 9 || len(raw) != 12 {
		return "", fmt.Errorf("Paseo server ID missing or malformed: %w", environment.ErrSpecDrift)
	}
	return value, nil
}

func (c *Client) readPaseoIdentity(ctx context.Context, spec environment.WorkerSpec) error {
	name := environment.PaseoIdentitySecretName(spec.ContainerID)
	sec, err := c.clientset.CoreV1().Secrets(c.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("%w: Paseo identity Secret %s; explicit migration or recovery required", environment.ErrObjectNotFound, name)
	}
	if err != nil {
		return fmt.Errorf("get Paseo identity Secret: %w", err)
	}
	return validatePaseoIdentitySecret(spec, sec)
}

func validatePaseoIdentitySecret(spec environment.WorkerSpec, sec *corev1.Secret) error {
	if err := verifyOwnership("Paseo identity Secret", sec.Name, sec.Labels, platformLabels(spec)); err != nil {
		return err
	}
	// Immutable Secrets keep the validated subPath input stable until explicit replacement.
	if sec.Immutable == nil || !*sec.Immutable || paseo.ValidateIdentity(sec.Data[paseo.IdentityFilename]) != nil {
		return fmt.Errorf("%w: Paseo identity Secret %s must contain a valid immutable identity", environment.ErrSpecDrift, sec.Name)
	}
	if spec.StorageLayoutVersion == environment.StorageLayoutV2 {
		_, err := paseoServerID(sec)
		return err
	}
	return nil
}

func (c *Client) provisionPaseoIdentity(ctx context.Context, spec environment.WorkerSpec, bundle *renderedBundle) error {
	name := environment.PaseoIdentitySecretName(spec.ContainerID)
	dep, err := c.clientset.AppsV1().Deployments(c.namespace).Get(ctx, bundle.Deployment.Name, metav1.GetOptions{})
	if err == nil {
		if err := verifyOwnership("deployment", dep.Name, dep.Labels, platformLabels(spec)); err != nil {
			return err
		}
		if err := validatePaseoIdentityMount(dep, spec.ContainerID); err != nil {
			return err
		}
		return c.readPaseoIdentity(ctx, spec)
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("check retained deployment: %w", err)
	}
	sec, err := c.clientset.CoreV1().Secrets(c.namespace).Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		return validatePaseoIdentitySecret(spec, sec)
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get Paseo identity Secret: %w", err)
	}
	// Retained data without its identity requires explicit migration or recovery.
	for _, pvc := range bundle.PVCs {
		live, err := c.clientset.CoreV1().PersistentVolumeClaims(c.namespace).Get(ctx, pvc.Name, metav1.GetOptions{})
		if err == nil {
			if err := verifyOwnership("pvc", live.Name, live.Labels, platformLabels(spec)); err != nil {
				return err
			}
			return fmt.Errorf("%w: retained PVC has no Paseo identity Secret; explicit migration required", environment.ErrObjectNotFound)
		}
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("check retained PVC: %w", err)
		}
	}
	data, err := paseo.NewIdentity()
	if err != nil {
		return err
	}
	var rawServerID [9]byte
	if _, err := rand.Read(rawServerID[:]); err != nil {
		return fmt.Errorf("generate stable Paseo server ID: %w", err)
	}
	immutable := true
	created, err := c.clientset.CoreV1().Secrets(c.namespace).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: platformLabels(spec)},
		Type:       corev1.SecretTypeOpaque, Immutable: &immutable,
		Data: map[string][]byte{
			paseo.IdentityFilename: data,
			paseoServerIDKey:       []byte("srv_" + base64.RawURLEncoding.EncodeToString(rawServerID[:])),
		},
	}, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return c.readPaseoIdentity(ctx, spec)
	}
	if err != nil {
		return fmt.Errorf("create Paseo identity Secret: %w", err)
	}
	return validatePaseoIdentitySecret(spec, created)
}

// Existing workers must be migrated explicitly, not rolled by drift repair.
func validatePaseoIdentityMount(dep *appsv1.Deployment, containerID string) error {
	invalid := fmt.Errorf("%w: Paseo identity requires its read-only Secret mount; explicit migration required", environment.ErrSpecDrift)
	volumeOK := false
	for _, v := range dep.Spec.Template.Spec.Volumes {
		if v.Name != paseoIdentityVolume {
			continue
		}
		s := v.Secret
		if s == nil || s.SecretName != environment.PaseoIdentitySecretName(containerID) || (s.Optional != nil && *s.Optional) || len(s.Items) != 1 {
			return invalid
		}
		volumeOK = s.Items[0].Key == paseo.IdentityFilename && s.Items[0].Path == paseo.IdentityFilename
	}
	if !volumeOK {
		return invalid
	}
	mounted := false
	for _, ctn := range dep.Spec.Template.Spec.Containers {
		homes := 0
		for _, e := range ctn.Env {
			if e.Name == "PASEO_HOME" {
				homes++
				if e.ValueFrom != nil || e.Value != paseo.IdentityHome {
					return invalid
				}
			}
		}
		if homes != 1 {
			return invalid
		}
		for _, m := range ctn.VolumeMounts {
			if m.Name == paseoIdentityVolume || m.MountPath == paseo.IdentityPath {
				if mounted || m.Name != paseoIdentityVolume || m.MountPath != paseo.IdentityPath || !m.ReadOnly || m.SubPath != paseo.IdentityFilename || m.SubPathExpr != "" {
					return invalid
				}
				mounted = true
			}
		}
	}
	if !mounted {
		return invalid
	}
	return nil
}
