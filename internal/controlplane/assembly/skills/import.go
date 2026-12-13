package skills

import (
	"context"

	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

// GitHubFetcher retrieves a public source; archive and selection policy remains here.
type GitHubFetcher func(context.Context, string, string) ([]File, Source, error)

type ImportRequest struct {
	Files      []File      `json:"files,omitempty"`
	Archive    []byte      `json:"archive,omitempty"`
	Format     string      `json:"format,omitempty"`
	Repository string      `json:"repository,omitempty"`
	Ref        string      `json:"ref,omitempty"`
	Selections []Selection `json:"selections,omitempty"`
}

type ImportResult struct {
	Candidates []Candidate
	Source     Source
	Items      []Skill
}

type importInputError string

func (e importInputError) Error() string { return string(e) }
func (e importInputError) Unwrap() error { return apperr.ErrInvalid }

func (s *Service) PrepareImport(ctx context.Context, req ImportRequest, preview bool, fetch GitHubFetcher) (ImportResult, error) {
	result := ImportResult{Source: Source{Kind: "upload"}}
	kinds := 0
	if req.Files != nil {
		kinds++
	}
	if req.Archive != nil {
		kinds++
	}
	if req.Repository != "" {
		kinds++
	}
	if kinds != 1 {
		return result, importInputError("choose exactly one directory upload, archive, or public GitHub repository")
	}
	files := req.Files
	var err error
	if req.Archive != nil {
		files, err = ReadArchive(req.Archive, req.Format)
	} else if req.Repository != "" {
		files, result.Source, err = fetch(ctx, req.Repository, req.Ref)
	}
	if err != nil {
		return result, err
	}
	if !preview && req.Repository != "" && req.Ref != result.Source.Commit {
		return result, importInputError("GitHub import requires the exact identified commit")
	}
	if preview {
		result.Candidates, err = Candidates(files)
		return result, err
	}
	if len(req.Selections) == 0 {
		return result, importInputError("select identified skills before importing")
	}
	result.Items, err = s.Import(ctx, files, result.Source, req.Selections)
	return result, err
}
