package k8s

import (
	"context"
	"fmt"
	"github.com/lorelum/agent-platform/internal/environment"
	"regexp"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const githubLabel = "agentplatform.io/github-config"

var githubID = regexp.MustCompile(`^github-[0-9a-f]{12}$`)

// GitHubSecrets is deliberately shared, not owned by any worker/purge inventory.
type GitHubSecrets struct{ client *Client }

func NewGitHubSecrets(client *Client) *GitHubSecrets { return &GitHubSecrets{client: client} }
func githubLabels(id string) map[string]string {
	return map[string]string{LabelManagedBy: ManagedByValue, githubLabel: id}
}
func (s *GitHubSecrets) read(ctx context.Context, id string) (*corev1.Secret, error) {
	if !githubID.MatchString(id) {
		return nil, fmt.Errorf("%w: invalid GitHub configuration id", environment.ErrInvalidSpec)
	}
	secret, err := s.client.clientset.CoreV1().Secrets(s.client.namespace).Get(ctx, id+"-pat", metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if err = verifyOwnership("GitHub PAT Secret", secret.Name, secret.Labels, githubLabels(id)); err != nil {
		return nil, err
	}
	return secret, nil
}
func (s *GitHubSecrets) ReadGitHubPAT(ctx context.Context, id string) ([]byte, error) {
	secret, err := s.read(ctx, id)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read GitHub PAT Secret: %w", err)
	}
	return secret.Data["token"], nil
}
func (s *GitHubSecrets) WriteGitHubPAT(ctx context.Context, id string, pat []byte) error {
	secret, err := s.read(ctx, id)
	if apierrors.IsNotFound(err) {
		_, err = s.client.clientset.CoreV1().Secrets(s.client.namespace).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: id + "-pat", Labels: githubLabels(id)}, Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"token": pat}}, metav1.CreateOptions{})
	} else if err == nil {
		secret.Data = map[string][]byte{"token": pat}
		_, err = s.client.clientset.CoreV1().Secrets(s.client.namespace).Update(ctx, secret, metav1.UpdateOptions{})
	}
	if err != nil {
		return fmt.Errorf("save GitHub PAT Secret: %w", err)
	}
	return nil
}
func (s *GitHubSecrets) DeleteGitHubPAT(ctx context.Context, id string) error {
	secret, err := s.read(ctx, id)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect GitHub PAT Secret: %w", err)
	}
	uid, rv := secret.UID, secret.ResourceVersion
	err = s.client.clientset.CoreV1().Secrets(s.client.namespace).Delete(ctx, secret.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete GitHub PAT Secret: %w", err)
	}
	return nil
}

// CheckGitHubSupply is admission-only. It never repairs or upgrades an old Pod.
func (c *Client) CheckGitHubSupply(ctx context.Context, spec environment.WorkerSpec) error {
	if spec.GHVersion != "2.97.0" || spec.ExistingRefs == nil {
		return fmt.Errorf("%w: explicit complete combination update required for managed gh", environment.ErrSpecDrift)
	}
	dep, err := c.clientset.AppsV1().Deployments(c.namespace).Get(ctx, spec.ExistingRefs.Deployment, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("inspect GitHub supply: %w", err)
	}
	if err = verifyOwnership("deployment", dep.Name, dep.Labels, map[string]string{LabelManagedBy: ManagedByValue, LabelContainerID: spec.ContainerID}); err != nil {
		return err
	}
	if dep.Spec.Template.Annotations["agentplatform.io/gh-version"] != "2.97.0" {
		return fmt.Errorf("%w: managed gh entry unavailable; explicitly update complete combination", environment.ErrSpecDrift)
	}
	for _, ctn := range dep.Spec.Template.Spec.Containers {
		if ctn.Name != "codex" {
			continue
		}
		if ctn.Image != spec.Image.Repository+":"+spec.Image.Tag {
			break
		}
		for _, m := range ctn.VolumeMounts {
			if m.Name == "github-auth" && m.MountPath == "/var/run/agent-platform/github" && m.ReadOnly && m.SubPath == "" && m.SubPathExpr == "" {
				for _, v := range dep.Spec.Template.Spec.Volumes {
					if v.Name == m.Name && (v.EmptyDir != nil || v.Secret != nil) {
						return nil
					}
				}
			}
		}
	}
	return fmt.Errorf("%w: managed GitHub directory projection unavailable; explicitly update complete combination", environment.ErrSpecDrift)
}
