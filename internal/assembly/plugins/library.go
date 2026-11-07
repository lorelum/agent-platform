package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/skills"
)

type Entry struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Version     string `json:"version,omitempty"`
}
type LibrarySource struct {
	ID        string  `json:"id"`
	Agent     string  `json:"agent"`
	URL       string  `json:"url"`
	Name      string  `json:"name"`
	Commit    string  `json:"commit"`
	Revision  int64   `json:"revision"`
	UpdatedAt string  `json:"updatedAt"`
	Plugins   []Entry `json:"plugins"`
}
type LibraryStore interface {
	ListPluginSources(context.Context, string) ([]LibrarySource, error)
	GetPluginSource(context.Context, string) (LibrarySource, error)
	SavePluginSource(context.Context, LibrarySource) (LibrarySource, error)
	DeletePluginSource(context.Context, string, int64) error
	DeletePluginEntry(context.Context, string, string, int64) error
}
type Fetcher func(context.Context, string, string) ([]skills.File, skills.Source, error)

// ConfigureLibrary keeps catalog persistence independent of worker availability.
func (s *Service) ConfigureLibrary(store LibraryStore, fetch Fetcher) {
	s.store, s.fetch = store, fetch
}
func validAgent(agent string) bool { return agent == "codex" || agent == "omp" }
func (s *Service) Sources(ctx context.Context, agent string) ([]LibrarySource, error) {
	if !validAgent(agent) {
		return nil, invalid()
	}
	if s.store == nil {
		return nil, apperr.ErrConflict
	}
	return s.store.ListPluginSources(ctx, agent)
}

var repoName = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
var segment = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9.-]*[a-zA-Z0-9])?$`)
var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

func nameOK(s string) bool { return len(s) <= 64 && segment.MatchString(s) }

var codexPluginName = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
var codexMarketplaceName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func nativeName(agent, value string, marketplace bool) bool {
	if agent == "omp" {
		return nameOK(value)
	}
	if marketplace {
		return codexMarketplaceName.MatchString(value)
	}
	return codexPluginName.MatchString(value) && !strings.HasPrefix(value, ".") && !strings.HasSuffix(value, ".") && !strings.Contains(value, "..")
}
func publicRepository(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" {
		return "", invalid()
	}
	repo := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), ".git")
	repo = strings.TrimPrefix(repo, "/")
	if !repoName.MatchString(repo) || strings.Contains(repo, "..") {
		return "", invalid()
	}
	return "https://github.com/" + repo, nil
}
func (s *Service) AddSource(ctx context.Context, agent, rawURL string) (LibrarySource, error) {
	if !validAgent(agent) {
		return LibrarySource{}, invalid()
	}
	repository, err := publicRepository(rawURL)
	if err != nil {
		return LibrarySource{}, err
	}
	if s.store == nil || s.fetch == nil {
		return LibrarySource{}, apperr.ErrConflict
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	files, fact, err := s.fetch(ctx, repository, agent)
	if err != nil {
		return LibrarySource{}, err
	}
	if !commitSHA.MatchString(fact.Commit) {
		return LibrarySource{}, invalid()
	}
	name, entries, err := parseCatalog(agent, files)
	if err != nil {
		return LibrarySource{}, fmt.Errorf("invalid %s marketplace catalog: %w", agent, err)
	}
	if len(entries) == 0 {
		return LibrarySource{}, fmt.Errorf("repository contains no compatible %s plugins: %w", agent, apperr.ErrInvalid)
	}
	id, err := skills.NewID("plugin-source-")
	if err != nil {
		return LibrarySource{}, err
	}
	out := LibrarySource{ID: id, Agent: agent, URL: repository, Name: name, Commit: fact.Commit, Revision: 1, UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano), Plugins: entries}
	return s.store.SavePluginSource(ctx, out)
}
func (s *Service) RemoveSource(ctx context.Context, id string, revision int64) error {
	if id == "" || revision < 1 {
		return invalid()
	}
	if s.store == nil {
		return apperr.ErrConflict
	}
	return s.store.DeletePluginSource(ctx, id, revision)
}
func (s *Service) RemoveEntry(ctx context.Context, id, name string, revision int64) error {
	if id == "" || (!nativeName("codex", name, false) && !nameOK(name)) || revision < 1 {
		return invalid()
	}
	if s.store == nil {
		return apperr.ErrConflict
	}
	return s.store.DeletePluginEntry(ctx, id, name, revision)
}
func (s *Service) Install(ctx context.Context, worker, agent, sourceID, plugin string, confirmed bool) (Result, error) {
	if !validAgent(agent) || !confirmed || !nativeName(agent, plugin, false) {
		return Result{}, invalid()
	}
	if s.store == nil {
		return Result{}, apperr.ErrConflict
	}
	source, err := s.store.GetPluginSource(ctx, sourceID)
	if err != nil {
		return Result{}, err
	}
	canonical, err := publicRepository(source.URL)
	if err != nil || canonical != source.URL || source.Agent != agent || !nativeName(agent, source.Name, true) {
		return Result{}, invalid()
	}
	for _, entry := range source.Plugins {
		if entry.Name == plugin {
			if entry.ID != plugin+"@"+source.Name {
				return Result{}, invalid()
			}
			return s.apply(ctx, worker, agent, Request{Action: "install", Target: entry.ID, Confirmed: true}, source.URL, source.Name)
		}
	}
	return Result{}, apperr.ErrNotFound
}

// CatalogPaths is the native metadata precedence shared by discovery and parsing.
func CatalogPaths(agent string) []string {
	paths := []string{".agents/plugins/marketplace.json", ".agents/plugins/api_marketplace.json", ".claude-plugin/marketplace.json", ".cursor-plugin/marketplace.json"}
	if agent == "omp" {
		paths = []string{".omp-plugin/marketplace.json", ".claude-plugin/marketplace.json"}
	}
	return paths
}

// Read native catalog metadata only. Never resolve packages or execute plugin files.
func parseCatalog(agent string, files []skills.File) (string, []Entry, error) {
	var data []byte
	for _, wanted := range CatalogPaths(agent) {
		for _, file := range files {
			if file.Path == wanted {
				if data != nil || len(file.Data) > 1<<20 || file.Mode&0170000 == 0120000 {
					return "", nil, invalid()
				}
				data = file.Data
			}
		}
		if data != nil {
			break
		}
	}
	if data == nil {
		return "", nil, invalid()
	}
	var catalog struct {
		Name  string `json:"name"`
		Owner *struct {
			Name *string `json:"name"`
		} `json:"owner"`
		Plugins []json.RawMessage `json:"plugins"`
	}
	if json.Unmarshal(data, &catalog) != nil || !nativeName(agent, catalog.Name, true) || catalog.Plugins == nil || len(catalog.Plugins) > 10000 || (agent == "omp" && (catalog.Owner == nil || catalog.Owner.Name == nil)) {
		return "", nil, invalid()
	}
	entries := make([]Entry, 0, len(catalog.Plugins))
	seen := map[string]bool{}
	for _, raw := range catalog.Plugins {
		var p struct {
			Name        string          `json:"name"`
			Source      json.RawMessage `json:"source"`
			Description string          `json:"description"`
			Version     string          `json:"version"`
			Policy      *struct {
				Installation   string `json:"installation"`
				Authentication string `json:"authentication"`
			} `json:"policy"`
		}
		valid := json.Unmarshal(raw, &p) == nil && nativeName(agent, p.Name, false) && !seen[strings.ToLower(p.Name)] && nativeSource(agent, p.Source)
		if agent == "codex" && p.Policy != nil {
			if p.Policy.Installation == "NOT_AVAILABLE" {
				continue
			}
			valid = valid && (p.Policy.Installation == "" || p.Policy.Installation == "AVAILABLE" || p.Policy.Installation == "INSTALLED_BY_DEFAULT") && (p.Policy.Authentication == "" || p.Policy.Authentication == "ON_INSTALL" || p.Policy.Authentication == "ON_USE")
		}
		if !valid {
			continue
		}
		if len(p.Description) > 4096 || len(p.Version) > 256 || strings.ContainsAny(p.Description+p.Version, "\x00\r") {
			return "", nil, invalid()
		}
		seen[strings.ToLower(p.Name)] = true
		entries = append(entries, Entry{ID: p.Name + "@" + catalog.Name, Name: p.Name, Description: p.Description, Version: p.Version})
	}
	return catalog.Name, entries, nil
}
func relativeSource(p string) bool {
	if p == "." || p == "./" {
		return true
	}
	if !strings.HasPrefix(p, "./") || strings.Contains(p, "\\") || strings.ContainsAny(p, "\x00\r\n") {
		return false
	}
	for _, part := range strings.Split(strings.TrimPrefix(p, "./"), "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}
func nativeSource(agent string, raw json.RawMessage) bool {
	var local string
	if json.Unmarshal(raw, &local) == nil {
		return (agent != "omp" || strings.HasPrefix(local, "./")) && relativeSource(local)
	}
	var src map[string]string
	if json.Unmarshal(raw, &src) != nil {
		return false
	}
	switch src["source"] {
	case "local":
		return agent == "codex" && relativeSource(src["path"])
	case "github":
		return agent == "omp" && repoName.MatchString(src["repo"]) && !strings.Contains(src["repo"], "..")
	case "url", "git-subdir":
		u, e := url.Parse(src["url"])
		return e == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && (src["source"] != "git-subdir" || src["path"] != "") && (src["path"] == "" || relativeSource("./"+strings.TrimPrefix(src["path"], "./")))
	case "npm":
		return npmPackage.MatchString(src["package"]) && (src["registry"] == "" || safeRegistry(src["registry"]))
	}
	return false
}

var npmPackage = regexp.MustCompile(`^(@[A-Za-z0-9_.-]+/)?[A-Za-z0-9_.-]+$`)

func safeRegistry(raw string) bool {
	u, e := url.Parse(raw)
	return e == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}
