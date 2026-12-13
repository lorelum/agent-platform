package github

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
var repositoryPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

func FetchGitHub(ctx context.Context, repository, ref string) ([]skills.File, skills.Source, error) {
	repository = strings.TrimSuffix(repository, ".git")
	if strings.HasPrefix(repository, "https://github.com/") {
		repository = strings.TrimPrefix(repository, "https://github.com/")
	}
	if !repositoryPattern.MatchString(repository) || strings.Contains(repository, "..") || len(ref) > 256 {
		return nil, skills.Source{}, fmt.Errorf("public GitHub owner/repository and ref required: %w", apperr.ErrInvalid)
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 45 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 3 || req.URL.Scheme != "https" || (req.URL.Host != "api.github.com" && req.URL.Host != "codeload.github.com") {
			return fmt.Errorf("GitHub redirect refused")
		}
		return nil
	}}
	fetch := func(address string, limit int) ([]byte, error) {
		req, e := http.NewRequestWithContext(ctx, "GET", address, nil)
		if e != nil {
			return nil, e
		}
		resp, e := client.Do(req)
		if e != nil {
			return nil, fmt.Errorf("GitHub fetch unavailable: %w", apperr.ErrInvalid)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, fmt.Errorf("public GitHub source unavailable (HTTP %d): %w", resp.StatusCode, apperr.ErrInvalid)
		}
		body, e := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
		if len(body) > limit {
			return nil, skills.ErrLimit
		}
		return body, e
	}
	commit := ref
	if !commitPattern.MatchString(commit) {
		if ref == "" {
			ref = "HEAD"
		}
		raw, e := fetch("https://api.github.com/repos/"+repository+"/commits/"+url.PathEscape(ref), 1<<20)
		if e != nil {
			return nil, skills.Source{}, e
		}
		var result struct {
			SHA string `json:"sha"`
		}
		if e = json.Unmarshal(raw, &result); e != nil || !commitPattern.MatchString(result.SHA) {
			return nil, skills.Source{}, apperr.ErrInvalid
		}
		commit = result.SHA
	}
	raw, err := fetch("https://codeload.github.com/"+repository+"/tar.gz/"+commit, skills.MaxUpload)
	if err != nil {
		return nil, skills.Source{}, err
	}
	files, err := skills.ReadArchive(raw, "tgz")
	if err != nil {
		return nil, skills.Source{}, err
	}
	for i := range files {
		_, relative, ok := strings.Cut(files[i].Path, "/")
		if !ok {
			return nil, skills.Source{}, apperr.ErrInvalid
		}
		files[i].Path = relative
	}
	return files, skills.Source{Kind: "github", Repository: "https://github.com/" + repository, Commit: commit}, nil
}
