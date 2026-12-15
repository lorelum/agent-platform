package usecase

import (
	"context"
	"errors"

	"github.com/lorelum/agent-platform/internal/controlplane/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/plugins"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"github.com/lorelum/agent-platform/internal/workercontract/mcpprojection"
)

var ErrPublicResourceUnchanged = errors.New("public resource content unchanged")

// PublicVersion is an independent release, not a private revision or an external binary pin.
type PublicVersion struct {
	ID             string                    `json:"id"`
	ResourceID     string                    `json:"resourceId"`
	Kind           string                    `json:"kind"`
	Name           string                    `json:"name"`
	AuthorID       string                    `json:"authorId"`
	Author         string                    `json:"author"`
	Version        int64                     `json:"version"`
	SourceID       string                    `json:"sourceId"`
	SourceRevision int64                     `json:"sourceRevision"`
	PublishedAt    string                    `json:"publishedAt"`
	Withdrawn      bool                      `json:"withdrawn"`
	Current        bool                      `json:"current"`
	Agent          string                    `json:"agent,omitempty"`
	Transport      string                    `json:"transport,omitempty"`
	Enabled        *bool                     `json:"enabled,omitempty"`
	SourceLabel    string                    `json:"sourceLabel,omitempty"`
	SourceKind     string                    `json:"sourceKind,omitempty"`
	PluginVersion  string                    `json:"pluginVersion,omitempty"`
	MCP            *mcpprojection.Source     `json:"mcp,omitempty"`
	Plugin         *plugins.LibrarySource    `json:"plugin,omitempty"`
	Skill          *skills.Skill             `json:"skill,omitempty"`
	Files          []skills.File             `json:"files,omitempty"`
	Instruction    *instructions.Instruction `json:"instruction,omitempty"`
}

type PublishResource struct {
	Kind     string `json:"kind"`
	SourceID string `json:"sourceId"`
	Revision int64  `json:"revision"`
	Plugin   string `json:"plugin,omitempty"`
}

type PublicCopy struct {
	Revision       int64          `json:"revision"`
	AppliedVersion int64          `json:"appliedVersion,omitempty"`
	Update         *PublicVersion `json:"update,omitempty"`
}

type PublicCopyStatus struct {
	CopyOf          string `json:"copyOf"`
	AppliedVersion  int64  `json:"appliedVersion,omitempty"`
	UpdateAvailable bool   `json:"updateAvailable"`
	LatestVersionID string `json:"latestVersionId,omitempty"`
	LatestVersion   int64  `json:"latestVersion,omitempty"`
}

// PublicLibrary coordinates the four existing owners; it does not execute effects.
type PublicLibrary interface {
	ListPublicVersions(ctx context.Context, kind string) ([]PublicVersion, error)
	GetPublicVersion(context.Context, string) (PublicVersion, error)
	PublishResource(context.Context, PublishResource) (PublicVersion, error)
	WithdrawPublicVersion(context.Context, string) error
	CopyPublicVersion(context.Context, string, string) (string, error)
	CheckPublicCopy(context.Context, string, string) (PublicCopy, error)
	ListPublicCopyStatuses(ctx context.Context, kind string) (map[string]PublicCopyStatus, error)
	UpdatePublicCopy(context.Context, string, string, string, int64) error
}
