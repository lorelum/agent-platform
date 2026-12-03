package skills

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/lorelum/agent-platform/internal/apperr"
	"sigs.k8s.io/yaml"
)

const (
	MaxCompressed      = 2 * 1024 * 1024
	MaxExpanded        = 8 * 1024 * 1024
	MaxFiles           = 1024
	MaxFile            = 2 * 1024 * 1024
	MaxUpload          = 16 * 1024 * 1024
	MaxArchiveExpanded = 32 * 1024 * 1024
	MaxArchiveEntries  = 4096
)

var ErrLimit = errors.New("skills content or transport limit exceeded")

type LimitError struct {
	Resource string
	Actual   int
	Maximum  int
}

func (e *LimitError) Error() string {
	return fmt.Sprintf("skills %s limit exceeded: %d > %d", e.Resource, e.Actual, e.Maximum)
}

func (e *LimitError) Unwrap() error { return ErrLimit }

var directoryPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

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
type Repository interface {
	GetSkill(context.Context, string) (Skill, error)
	SaveSkills(context.Context, []Skill) ([]Skill, error)
	ResolveSkillTemplate(context.Context, string) (SkillTemplate, []Skill, error)
}
type Service struct{ Store Repository }

func New(store Repository) *Service { return &Service{Store: store} }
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
		return &LimitError{Resource: "file count", Actual: len(files), Maximum: MaxFiles}
	}
	seen := map[string]bool{}
	total := 0
	for _, f := range files {
		if !validPath(f.Path) || (f.Mode != 0644 && f.Mode != 0755) || seen[f.Path] {
			return fmt.Errorf("invalid or duplicate file path: %w", apperr.ErrInvalid)
		}
		seen[f.Path] = true
		total += len(f.Data)
		if len(f.Data) > MaxFile {
			return &LimitError{Resource: "single-file bytes", Actual: len(f.Data), Maximum: MaxFile}
		}
		if total > MaxExpanded {
			return &LimitError{Resource: "expanded content bytes", Actual: total, Maximum: MaxExpanded}
		}
	}
	for name := range seen {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if seen[parent] {
				return fmt.Errorf("file is an ancestor: %w", apperr.ErrInvalid)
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
			return "", "", fmt.Errorf("duplicate or invalid target: %w", apperr.ErrInvalid)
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
	if entries > MaxFiles {
		return "", "", &LimitError{Resource: "file count", Actual: entries, Maximum: MaxFiles}
	}
	if total > MaxExpanded {
		return "", "", &LimitError{Resource: "expanded content bytes", Actual: total, Maximum: MaxExpanded}
	}
	raw, err := json.Marshal(contents)
	if err != nil {
		return "", "", err
	}
	if len(raw) > MaxExpanded {
		return "", "", &LimitError{Resource: "manifest bytes", Actual: len(raw), Maximum: MaxExpanded}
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
		return "", "", &LimitError{Resource: "compressed package bytes", Actual: b.Len(), Maximum: MaxCompressed}
	}
	return base64.StdEncoding.EncodeToString(b.Bytes()), Hash(raw), nil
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
			return "", fmt.Errorf("invalid skill frontmatter: %w", apperr.ErrInvalid)
		}
		if meta.Name != "" {
			return meta.Name, nil
		}
		return fallback, nil
	}
	return "", fmt.Errorf("unclosed skill frontmatter: %w", apperr.ErrInvalid)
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
		return &LimitError{Resource: "import file count", Actual: len(files), Maximum: MaxArchiveEntries}
	}
	total := 0
	seen := map[string]bool{}
	for _, f := range files {
		if !validPath(f.Path) || seen[f.Path] || (f.Mode != 0644 && f.Mode != 0755) {
			return fmt.Errorf("invalid import path: %w", apperr.ErrInvalid)
		}
		seen[f.Path] = true
		total += len(f.Data)
		if len(f.Data) > MaxFile {
			return &LimitError{Resource: "single-file bytes", Actual: len(f.Data), Maximum: MaxFile}
		}
		if total > MaxArchiveExpanded {
			return &LimitError{Resource: "import expanded bytes", Actual: total, Maximum: MaxArchiveExpanded}
		}
	}
	for name := range seen {
		for p := path.Dir(name); p != "."; p = path.Dir(p) {
			if seen[p] {
				return fmt.Errorf("conflicting import paths: %w", apperr.ErrInvalid)
			}
		}
	}
	return nil
}
func (s *Service) Import(ctx context.Context, files []File, source Source, selections []Selection) ([]Skill, error) {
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
	values := make([]Skill, 0, len(selections))
	for _, pick := range selections {
		candidate, ok := available[pick.Path]
		if !ok || candidate.Digest != pick.Digest {
			return nil, fmt.Errorf("source changed; identify again: %w", apperr.ErrConflict)
		}
		if !ValidName(pick.Name) || !ValidDirectory(pick.Directory) {
			return nil, fmt.Errorf("name and stable directory required: %w", apperr.ErrInvalid)
		}
		id := pick.ID
		if id == "" {
			if pick.Revision != 0 {
				return nil, apperr.ErrInvalid
			}
			id, err = NewID("skill-")
			if err != nil {
				return nil, err
			}
		} else {
			if pick.Revision <= 0 || seen[id] {
				return nil, apperr.ErrInvalid
			}
			old, e := s.Store.GetSkill(ctx, id)
			if e != nil {
				return nil, e
			}
			if old.Directory != pick.Directory || old.Revision != pick.Revision {
				return nil, fmt.Errorf("skill changed or directory immutable: %w", apperr.ErrConflict)
			}
		}
		seen[id] = true
		sub := subtree(files, pick.Path)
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
		values = append(values, Skill{ID: id, Name: pick.Name, Directory: pick.Directory, Revision: pick.Revision, Digest: Hash(raw), Source: meta, Content: raw})
	}
	return s.Store.SaveSkills(ctx, values)
}
func (s *Service) Resolve(ctx context.Context, id string) (SkillSnapshot, error) {
	if id == WorkerOrchestrationTemplateID {
		return resolveWorkerOrchestration()
	}
	template, skills, err := s.Store.ResolveSkillTemplate(ctx, id)
	if err != nil {
		return SkillSnapshot{}, err
	}
	snapshot := SkillSnapshot{TemplateID: id, TemplateRevision: template.Revision, Members: []SkillMember{}}
	contents := []Content{}
	for _, v := range skills {
		var files []File
		if err = json.Unmarshal(v.Content, &files); err != nil {
			return snapshot, fmt.Errorf("stored skill content: %w", err)
		}
		snapshot.Members = append(snapshot.Members, SkillMember{ID: v.ID, Directory: v.Directory, Revision: v.Revision, Digest: v.Digest})
		contents = append(contents, Content{Directory: v.Directory, Files: files})
	}
	snapshot.Package, snapshot.Digest, err = Pack(contents)
	return snapshot, err
}

func ReadArchive(data []byte, format string) ([]File, error) {
	if len(data) > MaxUpload {
		return nil, &LimitError{Resource: "upload bytes", Actual: len(data), Maximum: MaxUpload}
	}
	files := []File{}
	paths := map[string]bool{}
	count, total := 0, 0
	add := func(name string, dir bool, mode int, r io.Reader) error {
		count++
		name = strings.TrimSuffix(name, "/")
		if !validPath(name) || paths[name] {
			return fmt.Errorf("invalid or duplicate archive path: %w", apperr.ErrInvalid)
		}
		paths[name] = true
		if count > MaxArchiveEntries {
			return &LimitError{Resource: "archive entry count", Actual: count, Maximum: MaxArchiveEntries}
		}
		if dir {
			return nil
		}
		body, err := io.ReadAll(io.LimitReader(r, MaxFile+1))
		if err != nil {
			return err
		}
		total += len(body)
		if len(body) > MaxFile {
			return &LimitError{Resource: "single-file bytes", Actual: len(body), Maximum: MaxFile}
		}
		if total > MaxArchiveExpanded {
			return &LimitError{Resource: "archive expanded bytes", Actual: total, Maximum: MaxArchiveExpanded}
		}
		files = append(files, File{Path: name, Mode: mode, Data: body})
		return nil
	}
	switch format {
	case "zip":
		archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, fmt.Errorf("invalid zip: %w", apperr.ErrInvalid)
		}
		for _, entry := range archive.File {
			mode := entry.Mode()
			if !mode.IsRegular() && !mode.IsDir() {
				return nil, fmt.Errorf("archive links/special files forbidden: %w", apperr.ErrInvalid)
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
			return nil, fmt.Errorf("invalid gzip: %w", apperr.ErrInvalid)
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
				return nil, fmt.Errorf("invalid tar: %w", apperr.ErrInvalid)
			}
			if h.Typeflag == tar.TypeXGlobalHeader {
				continue
			}
			if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir {
				return nil, fmt.Errorf("archive links/special files forbidden: %w", apperr.ErrInvalid)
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
		return nil, fmt.Errorf("supported archives: zip, tgz: %w", apperr.ErrInvalid)
	}
	if err := validateImport(files); err != nil {
		return nil, err
	}
	return files, nil
}
