package controlplane

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/lorelum/agent-platform/internal/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/assembly/plugins"
	"github.com/lorelum/agent-platform/internal/assembly/skills"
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
	MCP            *mcp.Source               `json:"mcp,omitempty"`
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

type PublicUse struct {
	VersionID string          `json:"versionId"`
	Name      string          `json:"name"`
	Version   int64           `json:"version"`
	Kind      string          `json:"kind"`
	Target    string          `json:"target"`
	Result    json.RawMessage `json:"result,omitempty"`
}

// PublicLibrary coordinates the four existing owners; it does not execute effects.
type PublicLibrary interface {
	ListPublicVersions(ctx context.Context, kind string) ([]PublicVersion, error)
	GetPublicVersion(context.Context, string) (PublicVersion, error)
	PublishResource(context.Context, PublishResource) (PublicVersion, error)
	WithdrawPublicVersion(context.Context, string) error
	CopyPublicVersion(context.Context, string, string) (string, error)
	AcceptedPublicResources(context.Context, string) ([]PublicUse, error)
}
