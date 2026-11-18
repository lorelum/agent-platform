package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/assembly/plugins"
	"github.com/lorelum/agent-platform/internal/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane"
)

const publicColumns = `v.id,r.id,r.kind,r.author_id,a.username,v.version,r.source_id,v.source_revision,v.published_at,v.withdrawn`
const publicCurrent = `v.version=(SELECT MAX(latest.version) FROM public_versions latest WHERE latest.resource_id=v.resource_id)`
const publicFrom = ` FROM public_versions v JOIN public_resources r ON r.id=v.resource_id JOIN accounts a ON a.id=r.author_id`
const publicSelect = `SELECT ` + publicColumns + `,` + publicCurrent + `,v.document` + publicFrom

func scanPublic(row rowScanner) (controlplane.PublicVersion, error) {
	var v controlplane.PublicVersion
	var raw string
	if err := row.Scan(&v.ID, &v.ResourceID, &v.Kind, &v.AuthorID, &v.Author, &v.Version, &v.SourceID, &v.SourceRevision, &v.PublishedAt, &v.Withdrawn, &v.Current, &raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return v, apperr.ErrNotFound
		}
		return v, fmt.Errorf("read public version: %w", err)
	}
	var content controlplane.PublicVersion
	if err := json.Unmarshal([]byte(raw), &content); err != nil {
		return v, fmt.Errorf("decode public version: %w", err)
	}
	v.Name, v.MCP, v.Plugin, v.Skill, v.Files, v.Instruction = content.Name, content.MCP, content.Plugin, content.Skill, content.Files, content.Instruction
	return v, nil
}
func publicVersion(ctx context.Context, q queryer, id, kind string, available bool) (controlplane.PublicVersion, error) {
	v, err := scanPublic(q.QueryRowContext(ctx, publicSelect+` WHERE v.id=?`, id))
	if err != nil {
		return v, err
	}
	if kind != "" && v.Kind != kind {
		return v, apperr.ErrInvalid
	}
	if available && (v.Withdrawn || !v.Current) {
		return v, fmt.Errorf("public resource no longer available: %w", apperr.ErrConflict)
	}
	return v, nil
}
func (s *Store) GetPublicVersion(ctx context.Context, id string) (controlplane.PublicVersion, error) {
	return publicVersion(ctx, s.db, id, "", false)
}
func (s *Store) ListPublicVersions(ctx context.Context, kind string) ([]controlplane.PublicVersion, error) {
	query := `SELECT ` + publicColumns + `,json_extract(v.document,'$.name'),
		COALESCE(json_extract(v.document,'$.instruction.agent'),json_extract(v.document,'$.plugin.agent'),''),
		COALESCE(json_extract(v.document,'$.mcp.transport'),''),
		json_extract(v.document,'$.mcp.enabled'),
		COALESCE(json_extract(v.document,'$.skill.source.repository'),json_extract(v.document,'$.skill.source.path'),json_extract(v.document,'$.skill.directory'),json_extract(v.document,'$.plugin.name'),''),
		COALESCE(json_extract(v.document,'$.skill.source.kind'),json_extract(v.document,'$.plugin.kind'),''),
		COALESCE(json_extract(v.document,'$.plugin.plugins[0].version'),'')` + publicFrom
	args := []any{}
	query += ` WHERE ` + publicCurrent + ` AND NOT v.withdrawn`
	if kind != "" {
		query += ` AND r.kind=?`
		args = append(args, kind)
	}
	query += ` ORDER BY v.published_at DESC,r.id,v.version DESC`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list public versions: %w", err)
	}
	defer rows.Close()
	out := []controlplane.PublicVersion{}
	for rows.Next() {
		var v controlplane.PublicVersion
		v.Current = true
		var enabled sql.NullBool
		if err := rows.Scan(&v.ID, &v.ResourceID, &v.Kind, &v.AuthorID, &v.Author, &v.Version, &v.SourceID, &v.SourceRevision, &v.PublishedAt, &v.Withdrawn, &v.Name, &v.Agent, &v.Transport, &enabled, &v.SourceLabel, &v.SourceKind, &v.PluginVersion); err != nil {
			return nil, fmt.Errorf("read public version metadata: %w", err)
		}
		if enabled.Valid {
			v.Enabled = &enabled.Bool
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func publicKind(table string) string {
	switch table {
	case "skills":
		return "skill"
	case "instructions":
		return "instruction"
	case "mcp_sources":
		return "mcp"
	case "plugin_sources":
		return "plugin"
	}
	return ""
}
func isPublic(id string) bool { return strings.HasPrefix(id, "public-") }
func requirePublic(ctx context.Context, q queryer, id, kind string) error {
	_, err := publicVersion(ctx, q, id, kind, true)
	return err
}

// Publication identity excludes private revision and discovery provenance, not assembly inputs.
func samePublicContent(a, b controlplane.PublicVersion) bool {
	if a.Name != b.Name {
		return false
	}
	switch a.Kind {
	case "instruction":
		return b.Instruction != nil && a.Instruction.Agent == b.Instruction.Agent && a.Instruction.Content == b.Instruction.Content
	case "skill":
		return b.Skill != nil && a.Skill.Directory == b.Skill.Directory && slices.EqualFunc(a.Files, b.Files, func(x, y skills.File) bool {
			return x.Path == y.Path && x.Mode == y.Mode && bytes.Equal(x.Data, y.Data)
		})
	case "mcp":
		if b.MCP == nil {
			return false
		}
		x, y := *a.MCP, *b.MCP
		x.Revision, y.Revision = 0, 0
		return reflect.DeepEqual(x, y)
	case "plugin":
		x, y := a.Plugin, b.Plugin
		if y == nil || len(y.Plugins) != 1 || x.Agent != y.Agent || x.URL != y.URL || x.Kind != y.Kind || x.Name != y.Name {
			return false
		}
		p, q := x.Plugins[0], y.Plugins[0]
		if p.ID != q.ID || p.Name != q.Name || p.Description != q.Description || p.Version != q.Version {
			return false
		}
		if bytes.Equal(p.Source, q.Source) {
			return true
		}
		var pSource, qSource any
		return json.Unmarshal(p.Source, &pSource) == nil && json.Unmarshal(q.Source, &qSource) == nil && reflect.DeepEqual(pSource, qSource)
	}
	return false
}

func (s *Store) PublishResource(ctx context.Context, in controlplane.PublishResource) (controlplane.PublicVersion, error) {
	var out controlplane.PublicVersion
	table := map[string]string{"skill": "skills", "instruction": "instructions", "mcp": "mcp_sources", "plugin": "plugin_sources"}[in.Kind]
	if table == "" || in.Revision < 1 || accounts.OwnerID(ctx) == "" || isPublic(in.SourceID) {
		return out, apperr.ErrInvalid
	}
	err := s.withImmediateTx(ctx, func(q queryer) error {
		if err := checkOwner(ctx, q, table, in.SourceID); err != nil {
			return err
		}
		out.Kind, out.SourceID, out.SourceRevision = in.Kind, in.SourceID, in.Revision
		var revision int64
		switch in.Kind {
		case "skill":
			v, err := scanSkill(q.QueryRowContext(ctx, skillSelect+` WHERE id=?`, in.SourceID))
			if err != nil {
				return err
			}
			if err = json.Unmarshal(v.Content, &out.Files); err != nil {
				return fmt.Errorf("read skill files: %w", err)
			}
			out.Name, out.Skill, revision = v.Name, &v, v.Revision
		case "instruction":
			v, err := scanInstruction(q.QueryRowContext(ctx, `SELECT id,name,agent,revision,content FROM instructions WHERE id=?`, in.SourceID))
			if err != nil {
				return err
			}
			out.Name, out.Instruction, revision = v.Name, &v, v.Revision
		case "mcp":
			var raw string
			if err := q.QueryRowContext(ctx, `SELECT document,revision FROM mcp_sources WHERE id=?`, in.SourceID).Scan(&raw, &revision); err != nil {
				return err
			}
			var v mcp.Source
			if err := json.Unmarshal([]byte(raw), &v); err != nil {
				return err
			}
			// Database values are masks, never read the author's Secret. Publish keys only.
			for k := range v.Env {
				v.Env[k] = ""
			}
			for k := range v.Headers {
				v.Headers[k] = ""
			}
			v.SecretDigest = ""
			out.Name, out.MCP = v.Name, &v
		case "plugin":
			var raw string
			if err := q.QueryRowContext(ctx, `SELECT document,revision FROM plugin_sources WHERE id=?`, in.SourceID).Scan(&raw, &revision); err != nil {
				return err
			}
			var v plugins.LibrarySource
			if err := json.Unmarshal([]byte(raw), &v); err != nil {
				return err
			}
			found := false
			for _, p := range v.Plugins {
				if p.Name == in.Plugin {
					v.Plugins = []plugins.Entry{p}
					out.Name = p.Name
					found = true
					break
				}
			}
			if !found {
				return apperr.ErrNotFound
			}
			out.Plugin = &v
		}
		if revision != in.Revision {
			return apperr.ErrConfirmationExpired
		}
		if in.Kind != "plugin" {
			in.Plugin = ""
		}
		resource, err := skills.NewID("resource-")
		if err != nil {
			return err
		}
		if _, err = q.ExecContext(ctx, `INSERT INTO public_resources(id,kind,author_id,source_id,plugin,maintained_by) VALUES(?,?,?,?,?,?) ON CONFLICT(kind,author_id,source_id,plugin) DO NOTHING`, resource, in.Kind, accounts.OwnerID(ctx), in.SourceID, in.Plugin, accounts.ActorID(ctx)); err != nil {
			return err
		}
		if err = q.QueryRowContext(ctx, `SELECT id FROM public_resources WHERE kind=? AND author_id=? AND source_id=? AND plugin=?`, in.Kind, accounts.OwnerID(ctx), in.SourceID, in.Plugin).Scan(&out.ResourceID); err != nil {
			return err
		}
		latest, err := scanPublic(q.QueryRowContext(ctx, publicSelect+` WHERE v.resource_id=? ORDER BY v.version DESC LIMIT 1`, out.ResourceID))
		switch {
		case errors.Is(err, apperr.ErrNotFound):
			out.Version = 1
		case err != nil:
			return err
		default:
			if !latest.Withdrawn && samePublicContent(out, latest) {
				return controlplane.ErrPublicResourceUnchanged
			}
			out.Version = latest.Version + 1
		}
		raw, err := json.Marshal(out)
		if err != nil {
			return err
		}
		out.ID, err = skills.NewID("public-")
		if err != nil {
			return err
		}
		_, err = q.ExecContext(ctx, `INSERT INTO public_versions(id,resource_id,version,source_revision,document,maintained_by) VALUES(?,?,?,?,?,?)`, out.ID, out.ResourceID, out.Version, in.Revision, string(raw), accounts.ActorID(ctx))
		return err
	})
	if err != nil {
		return out, fmt.Errorf("publish resource: %w", err)
	}
	return s.GetPublicVersion(ctx, out.ID)
}
func (s *Store) WithdrawPublicVersion(ctx context.Context, id string) error {
	return s.withImmediateTx(ctx, func(q queryer) error {
		v, err := publicVersion(ctx, q, id, "", false)
		if err != nil {
			return err
		}
		if !v.Current {
			return apperr.ErrConflict
		}
		_, err = q.ExecContext(ctx, `UPDATE public_versions SET withdrawn=1,maintained_by=? WHERE id=?`, accounts.ActorID(ctx), id)
		return err
	})
}
func (s *Store) CopyPublicVersion(ctx context.Context, id, name string) (string, error) {
	if !skills.ValidName(name) || accounts.OwnerID(ctx) == "" {
		return "", apperr.ErrInvalid
	}
	privateID, err := skills.NewID("copy-")
	if err != nil {
		return "", err
	}
	err = s.withImmediateTx(ctx, func(q queryer) error {
		v, err := publicVersion(ctx, q, id, "", true)
		if err != nil {
			return err
		}
		switch v.Kind {
		case "skill":
			raw, err := json.Marshal(v.Files)
			if err != nil {
				return err
			}
			source, _ := json.Marshal(map[string]string{"kind": "public", "publicationId": id})
			_, err = q.ExecContext(ctx, `INSERT INTO skills(id,name,directory,revision,digest,source_json,content,owner_user_id) VALUES(?,?,?,1,?,?,?,?)`, privateID, name, v.Skill.Directory, v.Skill.Digest, string(source), raw, accounts.OwnerID(ctx))
			if err != nil {
				return err
			}
		case "instruction":
			_, err = q.ExecContext(ctx, `INSERT INTO instructions(id,name,agent,revision,content,owner_user_id) VALUES(?,?,?,1,?,?)`, privateID, name, v.Instruction.Agent, v.Instruction.Content, accounts.OwnerID(ctx))
			if err != nil {
				return err
			}
		case "plugin":
			p := *v.Plugin
			p.ID, p.Revision = privateID, 1
			raw, err := json.Marshal(p)
			if err != nil {
				return err
			}
			_, err = q.ExecContext(ctx, `INSERT INTO plugin_sources(id,agent,revision,document,owner_user_id) VALUES(?,?,1,?,?)`, privateID, p.Agent, string(raw), accounts.OwnerID(ctx))
			if err != nil {
				return mapStorageError("copy plugin", err)
			}
		default:
			return apperr.ErrInvalid // MCP copies use the existing Secret-backed save path.
		}
		_, err = q.ExecContext(ctx, `INSERT INTO public_resource_copies(kind,private_id,version_id,owner_id) VALUES(?,?,?,?)`, v.Kind, privateID, id, accounts.OwnerID(ctx))
		return err
	})
	if err != nil {
		return "", fmt.Errorf("copy public version: %w", err)
	}
	return privateID, nil
}

func (s *Store) AcceptPublicPlugin(ctx context.Context, worker, agent, plugin, id string, runtimeRevision int64) error {
	return s.withImmediateTx(ctx, func(q queryer) error {
		if err := checkOwner(ctx, q, "containers", worker); err != nil {
			return err
		}
		p, err := publicVersion(ctx, q, id, "plugin", true)
		if err != nil {
			return err
		}
		if p.Plugin.Agent != agent || len(p.Plugin.Plugins) != 1 || p.Plugin.Plugins[0].ID != plugin {
			return apperr.ErrInvalid
		}
		var status string
		var revision int64
		if err = q.QueryRowContext(ctx, `SELECT status,desired_revision FROM containers WHERE id=?`, worker).Scan(&status, &revision); err != nil {
			return err
		}
		if revision != runtimeRevision {
			return apperr.ErrConfirmationExpired
		}
		if status != "running" {
			return apperr.ErrConflict
		}
		result, _ := json.Marshal(plugins.Result{Status: "unknown", Native: "unknown", Persistence: "unknown", Effect: "new-session", Reason: "accepted-result-unconfirmed"})
		_, err = q.ExecContext(ctx, `INSERT INTO container_public_plugins(container_id,agent,plugin_id,version_id,result) VALUES(?,?,?,?,?) ON CONFLICT(container_id,agent,plugin_id) DO UPDATE SET version_id=excluded.version_id,result=excluded.result`, worker, agent, plugin, id, string(result))
		return err
	})
}
func (s *Store) SetPublicPluginResult(ctx context.Context, worker, agent, plugin, id string, result plugins.Result) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE container_public_plugins SET result=? WHERE container_id=? AND agent=? AND plugin_id=? AND version_id=?`, string(raw), worker, agent, plugin, id)
	if err != nil {
		return fmt.Errorf("write public plugin result: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return apperr.ErrConflict
	}
	return nil
}

func (s *Store) AcceptedPublicResources(ctx context.Context, worker string) ([]controlplane.PublicUse, error) {
	if err := checkOwner(ctx, s.db, "containers", worker); err != nil {
		return nil, err
	}
	out := []controlplane.PublicUse{}
	rows, err := s.db.QueryContext(ctx, `
	SELECT accepted.*,json_extract(v.document,'$.name'),v.version FROM (
	SELECT version_id,'plugin',agent||':'||plugin_id,result FROM container_public_plugins WHERE container_id=?
	UNION ALL SELECT CAST(j.value AS TEXT),'skill',j.key,COALESCE(json_extract(s.state_json,'$.operation'),json_object('status',json_extract(s.state_json,'$.initial.status'))) FROM container_skills s,json_each(s.state_json,'$.publicVersions') j WHERE s.container_id=?
	UNION ALL SELECT json_extract(state_json,'$.publicVersionId'),'instruction',agent,COALESCE(json_extract(state_json,'$.operation'),'{}') FROM container_instructions WHERE container_id=? AND json_extract(state_json,'$.publicVersionId') IS NOT NULL
	UNION ALL SELECT json_extract(s.value,'$.id'),'mcp',a.key,json_extract(c.document,'$.operation') FROM container_mcp c,json_each(c.document,'$.snapshot.agents') a,json_each(a.value) s WHERE c.container_id=? AND json_extract(s.value,'$.id') LIKE 'public-%'
	) accepted JOIN public_versions v ON v.id=accepted.version_id`, worker, worker, worker, worker)
	if err != nil {
		return nil, fmt.Errorf("read accepted public selections: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var v controlplane.PublicUse
		var raw string
		if err := rows.Scan(&v.VersionID, &v.Kind, &v.Target, &raw, &v.Name, &v.Version); err != nil {
			return nil, err
		}
		v.Result = json.RawMessage(raw)
		out = append(out, v)
	}
	return out, rows.Err()
}
