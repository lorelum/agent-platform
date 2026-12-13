package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

type AccountChecker struct{ Client *http.Client }

func NewAccountChecker() *AccountChecker {
	return &AccountChecker{Client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}
func (s *AccountChecker) CheckAccount(ctx context.Context, token string) (connections.Account, error) {
	if token == "" || strings.ContainsAny(token, "\r\n\x00") {
		return connections.Account{}, fmt.Errorf("GitHub credential unavailable: %w", apperr.ErrInvalid)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/user", nil)
	if err != nil {
		return connections.Account{}, fmt.Errorf("build GitHub account check: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "agent-platform")
	resp, err := s.Client.Do(req)
	if err != nil {
		return connections.Account{}, fmt.Errorf("GitHub account check unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return connections.Account{}, fmt.Errorf("GitHub account check returned HTTP %d: %w", resp.StatusCode, apperr.ErrInvalid)
	}
	var a connections.Account
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&a) != nil || a.ID <= 0 || a.Login == "" {
		return connections.Account{}, fmt.Errorf("invalid GitHub account response: %w", apperr.ErrInvalid)
	}
	a.Scopes = nil
	for _, scope := range strings.Split(resp.Header.Get("X-OAuth-Scopes"), ",") {
		if scope = strings.TrimSpace(scope); scope != "" {
			a.Scopes = append(a.Scopes, scope)
		}
	}
	// GitHub normalizes implied scopes; write:org/admin:org include read:org.
	org := slices.Contains(a.Scopes, "read:org") || slices.Contains(a.Scopes, "write:org") || slices.Contains(a.Scopes, "admin:org")
	if !slices.Contains(a.Scopes, "repo") || !slices.Contains(a.Scopes, "gist") || !org {
		return connections.Account{}, fmt.Errorf("GitHub OAuth base scopes not granted: %w", apperr.ErrInvalid)
	}
	return a, nil
}
