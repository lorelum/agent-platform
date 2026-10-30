package connections

type GitHubConfig struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	AccountID  int64  `json:"accountId"`
	Login      string `json:"login"`
	SecretName string `json:"secretName"`
}
