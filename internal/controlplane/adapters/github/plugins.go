package github

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/assembly/plugins"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

// FetchPluginCatalog reads the public Git HEAD advertisement and native metadata
// at that commit. No REST quota/auth, archive, plugin payload or dependency install.
func FetchPluginCatalog(ctx context.Context, repository, agent string) ([]skills.File, skills.Source, error) {
	githubRepo := strings.TrimPrefix(repository, "https://github.com/")
	gitSource := strings.HasPrefix(repository, "https://github.com/") && repositoryPattern.MatchString(githubRepo) && !strings.HasSuffix(repository, ".json")
	if agent == "omp" && !gitSource {
		u, err := url.Parse(repository)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, skills.Source{}, apperr.ErrInvalid
		}
		// User-provided catalog URLs must not turn CP into a private-network reader.
		transport := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
					return nil, apperr.ErrInvalid
				}
			}
			if len(ips) == 0 {
				return nil, apperr.ErrInvalid
			}
			return (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, network, net.JoinHostPort(ips[0].String(), port))
		}}
		defer transport.CloseIdleConnections()
		client := &http.Client{Transport: transport, Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, repository, nil)
		if err != nil {
			return nil, skills.Source{}, apperr.ErrInvalid
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, skills.Source{}, fmt.Errorf("public catalog unavailable: %w", apperr.ErrInvalid)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, skills.Source{}, apperr.ErrInvalid
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
		if err != nil || len(data) > 1<<20 {
			return nil, skills.Source{}, apperr.ErrInvalid
		}
		return []skills.File{{Path: plugins.CatalogPaths(agent)[0], Data: data}}, skills.Source{Kind: "http", Repository: repository}, nil
	}
	repo := strings.TrimPrefix(repository, "https://github.com/")
	if !repositoryPattern.MatchString(repo) || strings.Contains(repo, "..") || (agent != "codex" && agent != "omp") {
		return nil, skills.Source{}, fmt.Errorf("public GitHub marketplace required: %w", apperr.ErrInvalid)
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 45 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 3 || req.URL.Scheme != "https" || (req.URL.Host != "github.com" && req.URL.Host != "raw.githubusercontent.com") {
			return fmt.Errorf("GitHub metadata redirect refused")
		}
		return nil
	}}
	fetch := func(address string) ([]byte, int, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return nil, 0, err
		}
		if strings.HasSuffix(address, "?service=git-upload-pack") {
			req.Header.Set("Git-Protocol", "version=1")
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, 0, fmt.Errorf("GitHub metadata unavailable: %w", apperr.ErrInvalid)
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, resp.StatusCode, nil
		}
		if resp.StatusCode != http.StatusOK {
			return nil, resp.StatusCode, fmt.Errorf("GitHub metadata unavailable (HTTP %d): %w", resp.StatusCode, apperr.ErrInvalid)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
		if err != nil {
			return nil, resp.StatusCode, fmt.Errorf("GitHub metadata read failed: %w", apperr.ErrInvalid)
		}
		if len(data) > 1<<20 {
			return nil, resp.StatusCode, fmt.Errorf("marketplace metadata exceeds 1 MiB: %w", apperr.ErrInvalid)
		}
		return data, resp.StatusCode, nil
	}
	raw, status, err := fetch("https://github.com/" + repo + ".git/info/refs?service=git-upload-pack")
	if err != nil {
		return nil, skills.Source{}, err
	}
	if status != http.StatusOK {
		return nil, skills.Source{}, fmt.Errorf("public GitHub repository unavailable: %w", apperr.ErrInvalid)
	}
	commit, err := advertisedHEAD(raw)
	if err != nil {
		return nil, skills.Source{}, err
	}
	for _, path := range plugins.CatalogPaths(agent) {
		data, status, err := fetch("https://raw.githubusercontent.com/" + repo + "/" + commit + "/" + path)
		if err != nil {
			return nil, skills.Source{}, err
		}
		if status == http.StatusNotFound {
			continue
		}
		return []skills.File{{Path: path, Data: data}}, skills.Source{Kind: "github", Repository: repository, Commit: commit}, nil
	}
	return nil, skills.Source{}, fmt.Errorf("native %s marketplace catalog not found: %w", agent, apperr.ErrInvalid)
}

// Git protocol v0/v1 pkt-lines: use the exact HEAD ref, not the first branch.
func advertisedHEAD(raw []byte) (string, error) {
	for len(raw) >= 4 {
		size, err := strconv.ParseUint(string(raw[:4]), 16, 16)
		if err != nil || size == 3 || size > uint64(len(raw)) {
			break
		}
		if size < 4 {
			raw = raw[4:]
			continue
		}
		line := raw[4:size]
		if len(line) >= 45 && line[40] == ' ' && bytes.Equal(line[41:45], []byte("HEAD")) && (len(line) == 45 || line[45] == 0 || line[45] == '\n') && commitPattern.Match(line[:40]) {
			return string(line[:40]), nil
		}
		raw = raw[size:]
	}
	return "", fmt.Errorf("public Git HEAD revision unavailable: %w", apperr.ErrInvalid)
}
