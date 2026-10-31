package k8s

import (
	"context"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"github.com/lorelum/agent-platform/internal/environment"
	"net/http"
	"regexp"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const githubLabel = "agentplatform.io/github-config"

var githubID = regexp.MustCompile(`^github-[0-9a-f]{12}$`)

// Mark only OAuth writes: client-go retries Retry-After even for Create/Update.
type githubSaveRequest struct{}
type githubSaveTransport struct{ base http.RoundTripper }

func (t githubSaveTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := t.base.RoundTrip(r)
	if err != nil || r.Context().Value(githubSaveRequest{}) != true {
		return response, err
	}
	response.Header.Del("Retry-After")
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		_ = response.Body.Close()
		return nil, connections.ErrSaveUnknown
	}
	return response, nil
}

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
	secret, err := s.client.clientset.CoreV1().Secrets(s.client.namespace).Get(ctx, id+"-oauth", metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if err = verifyOwnership("GitHub OAuth Secret", secret.Name, secret.Labels, githubLabels(id)); err != nil {
		return nil, err
	}
	return secret, nil
}
func (s *GitHubSecrets) ReadGitHubToken(ctx context.Context, id string) ([]byte, error) {
	secret, err := s.read(ctx, id)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read GitHub OAuth Secret: %w", err)
	}
	return secret.Data["token"], nil
}
func (s *GitHubSecrets) WriteGitHubToken(ctx context.Context, id string, token []byte) error {
	secret, err := s.read(ctx, id)
	if apierrors.IsNotFound(err) {
		_, err = s.client.clientset.CoreV1().Secrets(s.client.namespace).Create(context.WithValue(ctx, githubSaveRequest{}, true), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: id + "-oauth", Labels: githubLabels(id)}, Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"token": token}}, metav1.CreateOptions{})
	} else if err == nil {
		secret.Data = map[string][]byte{"token": token}
		// Preserve resourceVersion: a delayed old request cannot overwrite a later save.
		_, err = s.client.clientset.CoreV1().Secrets(s.client.namespace).Update(context.WithValue(ctx, githubSaveRequest{}, true), secret, metav1.UpdateOptions{})
	} else {
		return fmt.Errorf("inspect GitHub OAuth Secret: %w", err)
	}
	if err != nil {
		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) || apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) || apierrors.IsNotFound(err) {
			return fmt.Errorf("save GitHub OAuth Secret rejected: %w", err)
		}
		return fmt.Errorf("%w: save GitHub OAuth Secret", connections.ErrSaveUnknown)
	}
	return nil
}
func (s *GitHubSecrets) DeleteGitHubToken(ctx context.Context, id string) error {
	secret, err := s.read(ctx, id)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect GitHub OAuth Secret: %w", err)
	}
	uid, rv := secret.UID, secret.ResourceVersion
	err = s.client.clientset.CoreV1().Secrets(s.client.namespace).Delete(ctx, secret.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete GitHub OAuth Secret: %w", err)
	}
	return nil
}

// RetireGitHubPATs is startup-only, before worker reconciliation or HTTP writes.
// No legacy credential is read as an OAuth credential, even if cleanup fails.
func (s *GitHubSecrets) RetireGitHubPATs(ctx context.Context) error {
	secrets, err := s.client.clientset.CoreV1().Secrets(s.client.namespace).List(ctx, metav1.ListOptions{LabelSelector: LabelManagedBy + "=" + ManagedByValue + "," + githubLabel})
	if err != nil {
		return fmt.Errorf("list retired GitHub Secrets: %w", err)
	}
	var failures []error
	for _, secret := range secrets.Items {
		id := secret.Labels[githubLabel]
		if !githubID.MatchString(id) || secret.Name != id+"-pat" {
			continue
		}
		if err := verifyOwnership("retired GitHub Secret", secret.Name, secret.Labels, githubLabels(id)); err != nil {
			return err
		}
		uid, rv := secret.UID, secret.ResourceVersion
		err := s.client.clientset.CoreV1().Secrets(s.client.namespace).Delete(ctx, secret.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}})
		if err != nil && !apierrors.IsNotFound(err) {
			failures = append(failures, fmt.Errorf("delete retired GitHub Secret %s: %w", secret.Name, err))
		}
	}
	return errors.Join(failures...)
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
