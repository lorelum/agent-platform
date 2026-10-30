package connections

import "context"

type SelectionReader interface {
	ContainerGitHubConfig(context.Context, string) (string, error)
	GetGitHubConfig(context.Context, string) (GitHubConfig, error)
}

// SelectedSecret preserves shared-current-PAT supply: it returns the named
// connection Secret, not a credential snapshot owned by the instance.
func SelectedSecret(ctx context.Context, store SelectionReader, containerID string) (string, error) {
	id, err := store.ContainerGitHubConfig(ctx, containerID)
	if err != nil || id == "" {
		return "", err
	}
	config, err := store.GetGitHubConfig(ctx, id)
	if err != nil {
		return "", err
	}
	return config.SecretName, nil
}
