package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

const managedTemplateColumns = `name, platform, image_digest, uid, gid,
 default_workdir, default_network, resource_profile, default_env_json, enabled, revision`

func marshalTemplateEnv(env map[string]string) (string, error) {
	if env == nil {
		env = map[string]string{}
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return "", fmt.Errorf("encode sandbox template defaultEnv: %w", err)
	}
	return string(raw), nil
}

func scanManagedTemplate(row rowScanner) (sandbox.ManagedTemplate, error) {
	var t sandbox.ManagedTemplate
	var envJSON string
	if err := row.Scan(
		&t.Name, &t.Platform, &t.ImageDigest, &t.UID, &t.GID,
		&t.DefaultWorkdir, &t.DefaultNetwork, &t.ResourceProfile, &envJSON,
		&t.Enabled, &t.Revision,
	); err != nil {
		return sandbox.ManagedTemplate{}, err
	}
	if err := json.Unmarshal([]byte(envJSON), &t.DefaultEnv); err != nil {
		return sandbox.ManagedTemplate{}, fmt.Errorf("decode sandbox template defaultEnv: %w", err)
	}
	if t.DefaultEnv == nil {
		t.DefaultEnv = map[string]string{}
	}
	if err := t.Validate(); err != nil {
		return sandbox.ManagedTemplate{}, fmt.Errorf("invalid stored sandbox template %q: %w", t.Name, err)
	}
	return t, nil
}

func getSandboxDaemon(ctx context.Context, q queryer) (sandbox.ManagedDaemon, error) {
	var d sandbox.ManagedDaemon
	var digest string
	err := q.QueryRowContext(ctx,
		`SELECT image_digest, revision FROM sandbox_daemon WHERE singleton = 1`).Scan(&digest, &d.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return sandbox.ManagedDaemon{ImageDigest: nil, Revision: 0}, nil
	}
	if err != nil {
		return sandbox.ManagedDaemon{}, err
	}
	if err := sandbox.ValidatePinnedDigest(digest, "imageDigest"); err != nil {
		return sandbox.ManagedDaemon{}, fmt.Errorf("invalid stored sandbox daemon digest: %w", err)
	}
	d.ImageDigest = &digest
	return d, nil
}

func getManagedTemplate(ctx context.Context, q queryer, name string) (sandbox.ManagedTemplate, error) {
	t, err := scanManagedTemplate(q.QueryRowContext(ctx,
		`SELECT `+managedTemplateColumns+` FROM sandbox_templates WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return sandbox.ManagedTemplate{}, sandbox.ErrNotFound
	}
	return t, err
}

func (s *Store) GetSandboxDaemon(ctx context.Context) (sandbox.ManagedDaemon, error) {
	return getSandboxDaemon(ctx, s.db)
}

func (s *Store) PutSandboxDaemon(ctx context.Context, imageDigest string, revision int64) (sandbox.ManagedDaemon, error) {
	if revision < 0 {
		return sandbox.ManagedDaemon{}, sandbox.ErrInvalidArgument
	}
	if err := sandbox.ValidatePinnedDigest(imageDigest, "imageDigest"); err != nil {
		return sandbox.ManagedDaemon{}, err
	}
	var out sandbox.ManagedDaemon
	err := s.withImmediateTx(ctx, func(q queryer) error {
		var (
			res sql.Result
			err error
		)
		if revision == 0 {
			res, err = q.ExecContext(ctx,
				`INSERT INTO sandbox_daemon (singleton, revision, image_digest)
				 VALUES (1, 1, ?) ON CONFLICT(singleton) DO NOTHING`,
				imageDigest)
		} else {
			res, err = q.ExecContext(ctx,
				`UPDATE sandbox_daemon SET revision = revision + 1, image_digest = ?
				 WHERE singleton = 1 AND revision = ?`,
				imageDigest, revision)
		}
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return sandbox.ErrAssetConflict
		}
		out, err = getSandboxDaemon(ctx, q)
		return err
	})
	return out, err
}

func (s *Store) ListManagedSandboxTemplates(ctx context.Context) ([]sandbox.ManagedTemplate, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+managedTemplateColumns+` FROM sandbox_templates ORDER BY name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []sandbox.ManagedTemplate{}
	for rows.Next() {
		t, err := scanManagedTemplate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) GetManagedSandboxTemplate(ctx context.Context, name string) (sandbox.ManagedTemplate, error) {
	return getManagedTemplate(ctx, s.db, name)
}

func (s *Store) CreateSandboxTemplate(ctx context.Context, tmpl sandbox.ManagedTemplate) (sandbox.ManagedTemplate, error) {
	if err := tmpl.Validate(); err != nil {
		return sandbox.ManagedTemplate{}, err
	}
	envRaw, err := marshalTemplateEnv(tmpl.DefaultEnv)
	if err != nil {
		return sandbox.ManagedTemplate{}, err
	}
	var out sandbox.ManagedTemplate
	err = s.withImmediateTx(ctx, func(q queryer) error {
		res, err := q.ExecContext(ctx,
			`INSERT INTO sandbox_templates (
				name, revision, enabled, platform, image_digest, uid, gid,
				default_workdir, default_network, resource_profile, default_env_json
			) VALUES (?, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(name) DO NOTHING`,
			tmpl.Name, tmpl.Enabled, tmpl.Platform, tmpl.ImageDigest,
			tmpl.UID, tmpl.GID, tmpl.DefaultWorkdir, tmpl.DefaultNetwork,
			tmpl.ResourceProfile, envRaw)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return sandbox.ErrAssetConflict
		}
		out, err = getManagedTemplate(ctx, q, tmpl.Name)
		return err
	})
	return out, err
}

func (s *Store) UpdateSandboxTemplate(ctx context.Context, name string, patch sandbox.TemplatePatch) (sandbox.ManagedTemplate, error) {
	if patch.Revision < 1 || !patch.HasChanges() {
		return sandbox.ManagedTemplate{}, sandbox.ErrInvalidArgument
	}
	var out sandbox.ManagedTemplate
	err := s.withImmediateTx(ctx, func(q queryer) error {
		cur, err := getManagedTemplate(ctx, q, name)
		if err != nil {
			return err
		}
		if cur.Revision != patch.Revision {
			return sandbox.ErrAssetConflict
		}
		next := cur.Apply(patch)
		if err := next.Validate(); err != nil {
			return err
		}
		envRaw, err := marshalTemplateEnv(next.DefaultEnv)
		if err != nil {
			return err
		}
		res, err := q.ExecContext(ctx,
			`UPDATE sandbox_templates
			 SET revision = revision + 1, enabled = ?, platform = ?, image_digest = ?,
			     uid = ?, gid = ?, default_workdir = ?, default_network = ?,
			     resource_profile = ?, default_env_json = ?
			 WHERE name = ? AND revision = ?`,
			next.Enabled, next.Platform, next.ImageDigest,
			next.UID, next.GID, next.DefaultWorkdir, next.DefaultNetwork,
			next.ResourceProfile, envRaw, name, patch.Revision)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return sandbox.ErrAssetConflict
		}
		out, err = getManagedTemplate(ctx, q, name)
		return err
	})
	return out, err
}

func lookupEnabledTemplate(ctx context.Context, q queryer, name string) (*sandbox.TemplateSpec, bool, error) {
	var (
		daemonDigest                                                      string
		tName, platform, imageDigest, workdir, network, profile, envJSON  sql.NullString
		uid, gid                                                          sql.NullInt64
	)
	err := q.QueryRowContext(ctx,
		`SELECT d.image_digest, t.name, t.platform, t.image_digest, t.uid, t.gid,
		        t.default_workdir, t.default_network, t.resource_profile, t.default_env_json
		 FROM sandbox_daemon d
		 LEFT JOIN sandbox_templates t ON t.name = ? AND t.enabled = 1
		 WHERE d.singleton = 1`,
		name).Scan(&daemonDigest, &tName, &platform, &imageDigest, &uid, &gid, &workdir, &network, &profile, &envJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("%w: lookup sandbox assets: %v", sandbox.ErrUnavailable, err)
	}
	if err := sandbox.ValidatePinnedDigest(daemonDigest, "daemonImageDigest"); err != nil {
		return nil, false, fmt.Errorf("%w: invalid stored sandbox daemon digest", sandbox.ErrUnavailable)
	}
	if !tName.Valid {
		return nil, true, nil
	}
	tmpl := sandbox.ManagedTemplate{
		Name:            tName.String,
		Platform:        platform.String,
		ImageDigest:     imageDigest.String,
		UID:             uid.Int64,
		GID:             gid.Int64,
		DefaultWorkdir:  workdir.String,
		DefaultNetwork:  network.String,
		ResourceProfile: profile.String,
		Enabled:         true,
	}
	if err := json.Unmarshal([]byte(envJSON.String), &tmpl.DefaultEnv); err != nil {
		return nil, false, fmt.Errorf("%w: decode sandbox template defaultEnv", sandbox.ErrUnavailable)
	}
	if tmpl.DefaultEnv == nil {
		tmpl.DefaultEnv = map[string]string{}
	}
	if err := tmpl.Validate(); err != nil {
		return nil, false, fmt.Errorf("%w: invalid stored sandbox template", sandbox.ErrUnavailable)
	}
	spec := tmpl.ToSpec(daemonDigest)
	return &spec, true, nil
}

func (s *Store) ListActiveSandboxTemplates(ctx context.Context) ([]sandbox.TemplateSpec, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT d.image_digest, t.name, t.platform, t.image_digest, t.uid, t.gid,
		        t.default_workdir, t.default_network, t.resource_profile, t.default_env_json
		 FROM sandbox_templates t
		 JOIN sandbox_daemon d ON d.singleton = 1
		 WHERE t.enabled = 1
		 ORDER BY t.name ASC`)
	if err != nil {
		return nil, fmt.Errorf("%w: list active sandbox templates: %v", sandbox.ErrUnavailable, err)
	}
	defer rows.Close()
	out := []sandbox.TemplateSpec{}
	for rows.Next() {
		var (
			daemonDigest, envJSON string
			tmpl                  sandbox.ManagedTemplate
		)
		if err := rows.Scan(
			&daemonDigest, &tmpl.Name, &tmpl.Platform, &tmpl.ImageDigest,
			&tmpl.UID, &tmpl.GID, &tmpl.DefaultWorkdir, &tmpl.DefaultNetwork,
			&tmpl.ResourceProfile, &envJSON,
		); err != nil {
			return nil, fmt.Errorf("%w: scan active sandbox template: %v", sandbox.ErrUnavailable, err)
		}
		if err := sandbox.ValidatePinnedDigest(daemonDigest, "daemonImageDigest"); err != nil {
			return nil, fmt.Errorf("%w: invalid stored sandbox daemon digest", sandbox.ErrUnavailable)
		}
		if err := json.Unmarshal([]byte(envJSON), &tmpl.DefaultEnv); err != nil {
			return nil, fmt.Errorf("%w: decode sandbox template defaultEnv", sandbox.ErrUnavailable)
		}
		if tmpl.DefaultEnv == nil {
			tmpl.DefaultEnv = map[string]string{}
		}
		if err := tmpl.Validate(); err != nil {
			return nil, fmt.Errorf("%w: invalid stored sandbox template", sandbox.ErrUnavailable)
		}
		out = append(out, tmpl.ToSpec(daemonDigest))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%w: iterate active sandbox templates: %v", sandbox.ErrUnavailable, err)
	}
	return out, nil
}

func (s *Store) GetActiveSandboxTemplate(ctx context.Context, name string) (sandbox.TemplateSpec, error) {
	tmpl, daemonReady, err := lookupEnabledTemplate(ctx, s.db, name)
	if err != nil {
		return sandbox.TemplateSpec{}, err
	}
	if !daemonReady {
		return sandbox.TemplateSpec{}, sandbox.ErrDaemonNotReady
	}
	if tmpl == nil {
		return sandbox.TemplateSpec{}, sandbox.ErrNotFound
	}
	return *tmpl, nil
}
