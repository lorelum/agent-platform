package github

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/environment"
)

const releaseRepository = "lorelum/agent-platform"
const releaseAPI = "https://api.github.com/repos/" + releaseRepository
const releaseBodyLimit = 4 << 20

// ResidentReleases uses only a dedicated Secret-mounted credential. No ambient
// gh login, worker OAuth credential, or registry credential participates.
type ResidentReleases struct {
	tokenFile string
	client    *http.Client
}

func NewResidentReleases(tokenFile string) (*ResidentReleases, error) {
	s := &ResidentReleases{tokenFile: tokenFile, client: &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	if _, err := s.token(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *ResidentReleases) token() (string, error) {
	f, err := os.Open(s.tokenFile)
	if err != nil {
		return "", fmt.Errorf("release credential file unavailable")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 4097))
	token := strings.TrimSpace(string(b))
	if err != nil || len(b) > 4096 || token == "" || strings.ContainsAny(token, "\r\n\x00") {
		return "", fmt.Errorf("release credential file invalid")
	}
	return token, nil
}

var baselinePattern = regexp.MustCompile(`^baseline-v([0-9]+)\.([0-9]+)$`)

type baselineTag struct {
	Name         string
	Major, Minor uint64
}

func parseBaseline(tag string) (baselineTag, bool) {
	m := baselinePattern.FindStringSubmatch(tag)
	if m == nil {
		return baselineTag{}, false
	}
	x, e1 := strconv.ParseUint(m[1], 10, 64)
	y, e2 := strconv.ParseUint(m[2], 10, 64)
	return baselineTag{tag, x, y}, e1 == nil && e2 == nil
}

func (s *ResidentReleases) get(ctx context.Context, path, token string, out any) error {
	b, _, err := s.request(ctx, releaseAPI+path, token, http.StatusOK)
	if err != nil {
		return err
	}
	if json.Unmarshal(b, out) != nil {
		return fmt.Errorf("release source returned invalid metadata")
	}
	return nil
}

func (s *ResidentReleases) request(ctx context.Context, endpoint, token string, status int) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil, "", fmt.Errorf("invalid release request")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "agent-platform")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("release source request unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != status {
		return nil, "", fmt.Errorf("release source returned HTTP %d", resp.StatusCode)
	}
	if status == http.StatusFound {
		return nil, resp.Header.Get("Location"), nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, releaseBodyLimit+1))
	if err != nil || len(b) > releaseBodyLimit {
		return nil, "", fmt.Errorf("release source response incomplete or too large")
	}
	return b, "", nil
}

// Resolve verifies one explicit baseline, or discovers the latest successful
// baseline when requestedTag is empty. Explicit requests never fall back.
func (s *ResidentReleases) Resolve(ctx context.Context, requestedTag string) (environment.ResidentRelease, error) {
	var tags []baselineTag
	if requestedTag != "" {
		tag, ok := parseBaseline(requestedTag)
		if !ok {
			return environment.ResidentRelease{}, fmt.Errorf("invalid baseline release tag: %w", apperr.ErrInvalid)
		}
		tags = append(tags, tag)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	token, err := s.token()
	if err != nil {
		return environment.ResidentRelease{}, err
	}
	if requestedTag == "" {
		complete := false
		for page := 1; page <= 10; page++ {
			var items []struct {
				Name string `json:"name"`
			}
			if err := s.get(ctx, fmt.Sprintf("/tags?per_page=100&page=%d", page), token, &items); err != nil {
				return environment.ResidentRelease{}, err
			}
			for _, item := range items {
				if tag, ok := parseBaseline(item.Name); ok {
					tags = append(tags, tag)
				} else if baselinePattern.MatchString(item.Name) {
					return environment.ResidentRelease{}, fmt.Errorf("baseline numeric version exceeds supported bound; latest cannot be established")
				}
			}
			if len(items) < 100 {
				complete = true
				break
			}
		}
		if !complete {
			return environment.ResidentRelease{}, fmt.Errorf("release tag listing exceeds supported bound; latest cannot be established")
		}
		sort.Slice(tags, func(i, j int) bool {
			return tags[i].Major > tags[j].Major || tags[i].Major == tags[j].Major && tags[i].Minor > tags[j].Minor
		})
	}
	for i, tag := range tags {
		if i == 20 {
			return environment.ResidentRelease{}, fmt.Errorf("release search bound reached; latest cannot be established")
		}
		run, found, err := s.successfulRun(ctx, tag.Name, token)
		if err != nil {
			return environment.ResidentRelease{}, err
		}
		if !found {
			continue
		}
		combination, err := s.candidate(ctx, tag.Name, run, token)
		if err != nil {
			return environment.ResidentRelease{}, err
		}
		return environment.ResidentRelease{Tag: tag.Name, URL: fmt.Sprintf("https://github.com/%s/actions/runs/%d", releaseRepository, run.ID), Combination: combination}, nil
	}
	return environment.ResidentRelease{}, fmt.Errorf("no verified successful baseline publication available")
}

type releaseRun struct {
	ID         int64  `json:"id"`
	Branch     string `json:"head_branch"`
	SHA        string `json:"head_sha"`
	Event      string `json:"event"`
	Conclusion string `json:"conclusion"`
	Path       string `json:"path"`
}

func (s *ResidentReleases) successfulRun(ctx context.Context, tag, token string) (releaseRun, bool, error) {
	var runs struct {
		Total int          `json:"total_count"`
		Runs  []releaseRun `json:"workflow_runs"`
	}
	// Only the newest successful run is needed: tags are immutable and its
	// release job must succeed, not merely the surrounding workflow.
	if err := s.get(ctx, "/actions/workflows/ci.yml/runs?branch="+tag+"&event=push&status=success&per_page=1", token, &runs); err != nil {
		return releaseRun{}, false, err
	}
	if runs.Total == 0 {
		return releaseRun{}, false, nil
	}
	if len(runs.Runs) != 1 {
		return releaseRun{}, false, fmt.Errorf("release run listing incomplete")
	}
	run := runs.Runs[0]
	if run.ID <= 0 || run.Branch != tag || run.Event != "push" || run.Conclusion != "success" || run.Path != ".github/workflows/ci.yml" {
		return run, false, fmt.Errorf("release run identity cannot be verified")
	}
	var jobs struct {
		Total int `json:"total_count"`
		Jobs  []struct {
			Name       string `json:"name"`
			Conclusion string `json:"conclusion"`
		} `json:"jobs"`
	}
	if err := s.get(ctx, fmt.Sprintf("/actions/runs/%d/jobs?per_page=100", run.ID), token, &jobs); err != nil {
		return run, false, err
	}
	if jobs.Total != len(jobs.Jobs) {
		return run, false, fmt.Errorf("release job listing incomplete")
	}
	for _, job := range jobs.Jobs {
		if job.Name == "retag release from sha digest (no build)" && job.Conclusion == "success" {
			return run, true, nil
		}
	}
	return run, false, nil
}

func (s *ResidentReleases) candidate(ctx context.Context, tag string, run releaseRun, token string) (environment.ResidentCombination, error) {
	var empty environment.ResidentCombination
	var list struct {
		Total     int `json:"total_count"`
		Artifacts []struct {
			ID      int64  `json:"id"`
			Name    string `json:"name"`
			Expired bool   `json:"expired"`
			Digest  string `json:"digest"`
			Run     struct {
				ID     int64  `json:"id"`
				SHA    string `json:"head_sha"`
				Branch string `json:"head_branch"`
			} `json:"workflow_run"`
		} `json:"artifacts"`
	}
	if err := s.get(ctx, fmt.Sprintf("/actions/runs/%d/artifacts?name=resident-candidate-%s&per_page=100", run.ID, tag), token, &list); err != nil {
		return empty, err
	}
	if list.Total != 1 || len(list.Artifacts) != 1 {
		return empty, fmt.Errorf("latest successful release candidate evidence missing or ambiguous")
	}
	a := list.Artifacts[0]
	if a.ID <= 0 || a.Name != "resident-candidate-"+tag || a.Expired || a.Run.ID != run.ID || a.Run.SHA != run.SHA || a.Run.Branch != tag {
		return empty, fmt.Errorf("latest successful release evidence expired or unverifiable")
	}
	_, location, err := s.request(ctx, fmt.Sprintf("%s/actions/artifacts/%d/zip", releaseAPI, a.ID), token, http.StatusFound)
	if err != nil {
		return empty, err
	}
	// GitHub's signed download URL is short-lived. Never forward Authorization
	// or log/return the URL (including errors from the HTTP client).
	if !strings.HasPrefix(location, "https://") {
		return empty, fmt.Errorf("release artifact download location invalid")
	}
	archive, _, err := s.request(ctx, location, "", http.StatusOK)
	if err != nil {
		return empty, err
	}
	digest := sha256.Sum256(archive)
	if a.Digest != "sha256:"+hex.EncodeToString(digest[:]) {
		return empty, fmt.Errorf("release artifact digest cannot be verified")
	}
	z, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil || len(z.File) != 1 || z.File[0].Name != "resident-candidate.json" || z.File[0].UncompressedSize64 > 64<<10 {
		return empty, fmt.Errorf("release candidate archive invalid")
	}
	f, err := z.File[0].Open()
	if err != nil {
		return empty, fmt.Errorf("release candidate archive unreadable")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, (64<<10)+1))
	if err != nil || len(b) > 64<<10 {
		return empty, fmt.Errorf("release candidate incomplete")
	}
	var candidate environment.ResidentCombination
	if json.Unmarshal(b, &candidate) != nil || candidate.Validate() != nil {
		return empty, fmt.Errorf("release candidate invalid or unsupported by this control plane")
	}
	prefix := "ghcr.io/" + releaseRepository + "/"
	if candidate.Base.Repository != prefix+"resident-worker" || candidate.Base.Tag != tag || len(candidate.Agents) != 2 {
		return empty, fmt.Errorf("release candidate does not describe the complete publication")
	}
	for _, agent := range []string{"codex", "omp"} {
		image := candidate.Agents[agent]
		if image.Repository != prefix+agent+"-assets" || image.Tag != tag {
			return empty, fmt.Errorf("release candidate asset identity invalid")
		}
	}
	return candidate, nil
}
