package skillhub

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/lorelum/agent-platform/internal/storage"
	"sigs.k8s.io/yaml"
)

const (
	MaxCompressed      = 640 * 1024
	MaxExpanded        = 8 * 1024 * 1024
	MaxFiles           = 1024
	MaxFile            = 2 * 1024 * 1024
	MaxUpload          = 16 * 1024 * 1024
	MaxArchiveExpanded = 32 * 1024 * 1024
	MaxArchiveEntries  = 4096
)

var ErrLimit = errors.New("skills content or transport limit exceeded")

var directoryPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
var repositoryPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

type File struct {
	Path string `json:"path"`
	Mode int    `json:"mode"`
	Data []byte `json:"data"`
}
type Content struct {
	Directory string `json:"directory"`
	Files     []File `json:"files"`
}
type Source struct {
	Kind       string `json:"kind"`
	Repository string `json:"repository,omitempty"`
	Commit     string `json:"commit,omitempty"`
	Path       string `json:"path,omitempty"`
}
type Candidate struct {
	Path   string `json:"path"`
	Name   string `json:"name"`
	Digest string `json:"digest"`
	Files  int    `json:"files"`
	Bytes  int    `json:"bytes"`
}
type Selection struct {
	Path      string `json:"path"`
	Digest    string `json:"digest"`
	ID        string `json:"id,omitempty"`
	Revision  int64  `json:"revision,omitempty"`
	Name      string `json:"name"`
	Directory string `json:"directory"`
}
type Service struct{ Store *storage.Store }

func New(store *storage.Store) *Service { return &Service{Store: store} }
func NewID(prefix string) (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate identity: %w", err)
	}
	return prefix + hex.EncodeToString(b[:]), nil
}
func Hash(data []byte) string      { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }
func ValidDirectory(s string) bool { return directoryPattern.MatchString(s) }
func ValidName(s string) bool      { return strings.TrimSpace(s) != "" && len(s) <= 256 }
func validPath(s string) bool {
	if s == "" || len(s) > 240 || strings.ContainsAny(s, "\\:\x00\r\n") || strings.HasPrefix(s, "/") {
		return false
	}
	for _, p := range strings.Split(s, "/") {
		if p == "" || p == "." || p == ".." {
			return false
		}
		for _, r := range p {
			if r < 32 || r == 127 {
				return false
			}
		}
	}
	return true
}
func ValidateFiles(files []File) error {
	if len(files) > MaxFiles {
		return fmt.Errorf("more than %d files: %w", MaxFiles, ErrLimit)
	}
	seen := map[string]bool{}
	total := 0
	for _, f := range files {
		if !validPath(f.Path) || (f.Mode != 0644 && f.Mode != 0755) || seen[f.Path] {
			return fmt.Errorf("invalid or duplicate file path: %w", storage.ErrInvalid)
		}
		seen[f.Path] = true
		total += len(f.Data)
		if len(f.Data) > MaxFile || total > MaxExpanded {
			return fmt.Errorf("file content exceeds limit: %w", ErrLimit)
		}
	}
	for name := range seen {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if seen[parent] {
				return fmt.Errorf("file is an ancestor: %w", storage.ErrInvalid)
			}
		}
	}
	return nil
}
func canonical(files []File) ([]byte, error) {
	files = append([]File(nil), files...)
	for i := range files {
		if files[i].Data == nil {
			files[i].Data = []byte{}
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return json.Marshal(files)
}
func Pack(contents []Content) (string, string, error) {
	total, entries := 0, 0
	seen := map[string]bool{}
	for _, c := range contents {
		if !ValidDirectory(c.Directory) || seen[c.Directory] {
			return "", "", fmt.Errorf("duplicate or invalid target: %w", storage.ErrInvalid)
		}
		seen[c.Directory] = true
		if err := ValidateFiles(c.Files); err != nil {
			return "", "", err
		}
		entries += len(c.Files)
		for _, f := range c.Files {
			total += len(f.Data)
		}
	}
	if total > MaxExpanded || entries > MaxFiles {
		return "", "", fmt.Errorf("injection exceeds expanded limit: %w", ErrLimit)
	}
	raw, err := json.Marshal(contents)
	if err != nil {
		return "", "", err
	}
	if len(raw) > MaxExpanded {
		return "", "", fmt.Errorf("decompressed manifest exceeds 8 MiB: %w", ErrLimit)
	}
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	if _, err = gz.Write(raw); err != nil {
		return "", "", err
	}
	if err = gz.Close(); err != nil {
		return "", "", err
	}
	if b.Len() > MaxCompressed {
		return "", "", fmt.Errorf("injection exceeds 640 KiB compressed limit: %w", ErrLimit)
	}
	// []byte marshals to base64, exactly the representation sent over IPC.
	encoded, err := json.Marshal(b.Bytes())
	if err != nil {
		return "", "", err
	}
	return string(encoded[1 : len(encoded)-1]), Hash(raw), nil
}
func Candidates(files []File) ([]Candidate, error) {
	if err := validateImport(files); err != nil {
		return nil, err
	}
	roots := []string{}
	for _, f := range files {
		if path.Base(f.Path) == "SKILL.md" {
			roots = append(roots, path.Dir(f.Path))
		}
	}
	sort.Strings(roots)
	out := []Candidate{}
	for _, root := range roots {
		sub := subtree(files, root)
		raw, err := canonical(sub)
		if err != nil {
			return nil, err
		}
		n := 0
		for _, f := range sub {
			n += len(f.Data)
		}
		name := path.Base(root)
		for _, file := range sub {
			if file.Path == "SKILL.md" {
				name, err = skillName(file.Data, name)
				if err != nil {
					return nil, fmt.Errorf("%s/SKILL.md: %w", root, err)
				}
				break
			}
		}
		out = append(out, Candidate{Path: root, Name: name, Digest: Hash(raw), Files: len(sub), Bytes: n})
	}
	return out, nil
}
func skillName(data []byte, fallback string) (string, error) {
	lines := strings.Split(strings.ReplaceAll(strings.TrimPrefix(string(data), "\ufeff"), "\r\n", "\n"), "\n")
	if lines[0] != "---" {
		return fallback, nil
	}
	for i := 1; i < len(lines); i++ {
		if lines[i] != "---" {
			continue
		}
		var meta struct {
			Name string `json:"name"`
		}
		if err := yaml.Unmarshal([]byte(strings.Join(lines[1:i], "\n")), &meta); err != nil {
			return "", fmt.Errorf("invalid skill frontmatter: %w", storage.ErrInvalid)
		}
		if meta.Name != "" {
			return meta.Name, nil
		}
		return fallback, nil
	}
	return "", fmt.Errorf("unclosed skill frontmatter: %w", storage.ErrInvalid)
}

func subtree(files []File, root string) []File {
	out := []File{}
	for _, f := range files {
		if root == "." {
			out = append(out, f)
		} else if name, ok := strings.CutPrefix(f.Path, root+"/"); ok {
			f.Path = name
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}
func validateImport(files []File) error {
	if len(files) > MaxArchiveEntries {
		return fmt.Errorf("too many import files: %w", ErrLimit)
	}
	total := 0
	seen := map[string]bool{}
	for _, f := range files {
		if !validPath(f.Path) || seen[f.Path] || (f.Mode != 0644 && f.Mode != 0755) {
			return fmt.Errorf("invalid import path: %w", storage.ErrInvalid)
		}
		seen[f.Path] = true
		total += len(f.Data)
		if len(f.Data) > MaxFile || total > MaxArchiveExpanded {
			return fmt.Errorf("import expanded limit exceeded: %w", ErrLimit)
		}
	}
	for name := range seen {
		for p := path.Dir(name); p != "."; p = path.Dir(p) {
			if seen[p] {
				return fmt.Errorf("conflicting import paths: %w", storage.ErrInvalid)
			}
		}
	}
	return nil
}
func (s *Service) Import(ctx context.Context, files []File, source Source, selections []Selection) ([]storage.Skill, error) {
	candidates, err := Candidates(files)
	if err != nil {
		return nil, err
	}
	available := map[string]Candidate{}
	for _, c := range candidates {
		available[c.Path] = c
	}
	seen := map[string]bool{}
	// Validate every selected payload before the first current-content replacement.
	values := make([]storage.Skill, 0, len(selections))
	for _, pick := range selections {
		candidate, ok := available[pick.Path]
		if !ok || candidate.Digest != pick.Digest {
			return nil, fmt.Errorf("source changed; identify again: %w", storage.ErrConflict)
		}
		if !ValidName(pick.Name) || !ValidDirectory(pick.Directory) {
			return nil, fmt.Errorf("name and stable directory required: %w", storage.ErrInvalid)
		}
		id := pick.ID
		if id == "" {
			if pick.Revision != 0 {
				return nil, storage.ErrInvalid
			}
			id, err = NewID("skill-")
			if err != nil {
				return nil, err
			}
		} else {
			if pick.Revision <= 0 || seen[id] {
				return nil, storage.ErrInvalid
			}
			old, e := s.Store.GetSkill(ctx, id)
			if e != nil {
				return nil, e
			}
			if old.Directory != pick.Directory || old.Revision != pick.Revision {
				return nil, fmt.Errorf("skill changed or directory immutable: %w", storage.ErrConflict)
			}
		}
		seen[id] = true
		sub := subtree(files, pick.Path)
		if err = ValidateFiles(sub); err != nil {
			return nil, err
		}
		if _, _, err = Pack([]Content{{Directory: pick.Directory, Files: sub}}); err != nil {
			return nil, err
		}
		raw, e := canonical(sub)
		if e != nil {
			return nil, e
		}
		src := source
		src.Path = pick.Path
		meta, e := json.Marshal(src)
		if e != nil {
			return nil, e
		}
		values = append(values, storage.Skill{ID: id, Name: pick.Name, Directory: pick.Directory, Digest: Hash(raw), Source: meta, Content: raw})
	}
	for i := range values {
		values[i].Revision = selections[i].Revision
	}
	return s.Store.SaveSkills(ctx, values)
}
func (s *Service) Resolve(ctx context.Context, id string) (storage.SkillSnapshot, error) {
	template, skills, err := s.Store.ResolveSkillTemplate(ctx, id)
	if err != nil {
		return storage.SkillSnapshot{}, err
	}
	snapshot := storage.SkillSnapshot{TemplateID: id, TemplateRevision: template.Revision, Members: []storage.SkillMember{}}
	contents := []Content{}
	for _, v := range skills {
		var files []File
		if err = json.Unmarshal(v.Content, &files); err != nil {
			return snapshot, fmt.Errorf("stored skill content: %w", err)
		}
		snapshot.Members = append(snapshot.Members, storage.SkillMember{ID: v.ID, Directory: v.Directory, Revision: v.Revision, Digest: v.Digest})
		contents = append(contents, Content{Directory: v.Directory, Files: files})
	}
	snapshot.Package, snapshot.Digest, err = Pack(contents)
	return snapshot, err
}

func ReadArchive(data []byte, format string) ([]File, error) {
	if len(data) > MaxUpload {
		return nil, ErrLimit
	}
	files := []File{}
	paths := map[string]bool{}
	count, total := 0, 0
	add := func(name string, dir bool, mode int, r io.Reader) error {
		count++
		name = strings.TrimSuffix(name, "/")
		if !validPath(name) || paths[name] {
			return fmt.Errorf("invalid or duplicate archive path: %w", storage.ErrInvalid)
		}
		paths[name] = true
		if count > MaxArchiveEntries {
			return ErrLimit
		}
		if dir {
			return nil
		}
		body, err := io.ReadAll(io.LimitReader(r, MaxFile+1))
		if err != nil {
			return err
		}
		total += len(body)
		if len(body) > MaxFile || total > MaxArchiveExpanded {
			return ErrLimit
		}
		files = append(files, File{Path: name, Mode: mode, Data: body})
		return nil
	}
	switch format {
	case "zip":
		archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, fmt.Errorf("invalid zip: %w", storage.ErrInvalid)
		}
		for _, entry := range archive.File {
			mode := entry.Mode()
			if !mode.IsRegular() && !mode.IsDir() {
				return nil, fmt.Errorf("archive links/special files forbidden: %w", storage.ErrInvalid)
			}
			r, e := entry.Open()
			if e != nil {
				return nil, e
			}
			m := 0644
			if mode&0111 != 0 {
				m = 0755
			}
			e = add(entry.Name, mode.IsDir(), m, r)
			r.Close()
			if e != nil {
				return nil, e
			}
		}
	case "tgz":
		gz, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("invalid gzip: %w", storage.ErrInvalid)
		}
		defer gz.Close()
		expanded := &io.LimitedReader{R: gz, N: MaxArchiveExpanded + MaxArchiveEntries*1024 + 1}
		tr := tar.NewReader(expanded)
		for {
			h, e := tr.Next()
			if e == io.EOF {
				_, e = io.Copy(io.Discard, expanded)
				if e != nil {
					return nil, e
				}
				break
			}
			if e != nil {
				return nil, fmt.Errorf("invalid tar: %w", storage.ErrInvalid)
			}
			if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir {
				return nil, fmt.Errorf("archive links/special files forbidden: %w", storage.ErrInvalid)
			}
			m := 0644
			if h.Mode&0111 != 0 {
				m = 0755
			}
			if e = add(h.Name, h.Typeflag == tar.TypeDir, m, tr); e != nil {
				return nil, e
			}
		}
		if expanded.N == 0 {
			return nil, ErrLimit
		}
	default:
		return nil, fmt.Errorf("supported archives: zip, tgz: %w", storage.ErrInvalid)
	}
	if err := validateImport(files); err != nil {
		return nil, err
	}
	return files, nil
}
func FetchGitHub(ctx context.Context, repository, ref string) ([]File, Source, error) {
	repository = strings.TrimSuffix(repository, ".git")
	if strings.HasPrefix(repository, "https://github.com/") {
		repository = strings.TrimPrefix(repository, "https://github.com/")
	}
	if !repositoryPattern.MatchString(repository) || strings.Contains(repository, "..") || len(ref) > 256 {
		return nil, Source{}, fmt.Errorf("public GitHub owner/repository and ref required: %w", storage.ErrInvalid)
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
			return nil, fmt.Errorf("GitHub fetch unavailable: %w", storage.ErrInvalid)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, fmt.Errorf("public GitHub source unavailable (HTTP %d): %w", resp.StatusCode, storage.ErrInvalid)
		}
		body, e := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
		if len(body) > limit {
			return nil, ErrLimit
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
			return nil, Source{}, e
		}
		var result struct {
			SHA string `json:"sha"`
		}
		if e = json.Unmarshal(raw, &result); e != nil || !commitPattern.MatchString(result.SHA) {
			return nil, Source{}, storage.ErrInvalid
		}
		commit = result.SHA
	}
	raw, err := fetch("https://codeload.github.com/"+repository+"/tar.gz/"+commit, MaxUpload)
	if err != nil {
		return nil, Source{}, err
	}
	files, err := ReadArchive(raw, "tgz")
	if err != nil {
		return nil, Source{}, err
	}
	for i := range files {
		_, relative, ok := strings.Cut(files[i].Path, "/")
		if !ok {
			return nil, Source{}, storage.ErrInvalid
		}
		files[i].Path = relative
	}
	return files, Source{Kind: "github", Repository: "https://github.com/" + repository, Commit: commit}, nil
}
