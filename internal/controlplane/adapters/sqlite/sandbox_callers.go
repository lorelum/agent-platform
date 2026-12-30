package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

// BootstrapSandboxCallers serializes the one-time import with its completion marker.
// load only parses local configuration. Never inspect stale input after initialization.
func (s *Store) BootstrapSandboxCallers(ctx context.Context, load func() ([]sandbox.CallerSeed, error), reserved ...[32]byte) error {
	return s.withImmediateTx(ctx, func(q queryer) error {
		var initialized bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sandbox_caller_bootstrap)`).Scan(&initialized); err != nil {
			return err
		}
		if !initialized {
			seeds, err := load()
			if err != nil {
				return err
			}
			for _, seed := range seeds {
				if err := seed.Validate(); err != nil {
					return err
				}
				if len(seed.Digests) == 0 {
					return errors.New("sandbox caller requires credentials")
				}
				if err := insertCaller(ctx, q, seed.CallerPolicy, true); err != nil {
					return err
				}
				for _, digest := range seed.Digests {
					if _, err := insertCallerKey(ctx, q, seed.CallerID, digest); err != nil {
						return err
					}
				}
			}
			if _, err := q.ExecContext(ctx, `INSERT INTO sandbox_caller_bootstrap VALUES (1)`); err != nil {
				return err
			}
		}
		// Management credentials may themselves have changed across a restart.
		for _, digest := range reserved {
			var used bool
			if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sandbox_caller_keys WHERE digest=?)`, digest[:]).Scan(&used); err != nil {
				return err
			}
			if used {
				return errors.New("sandbox caller credential conflicts with management credentials")
			}
		}
		return nil
	})
}

func insertCaller(ctx context.Context, q queryer, p sandbox.CallerPolicy, importing bool) error {
	gateway, err := json.Marshal(p.Gateway)
	if err != nil {
		return err
	}
	result, err := q.ExecContext(ctx, `INSERT INTO sandbox_callers (caller_id, revision, enabled, max_active, max_queued, allow_internet, gateway_json)
		VALUES (?,1,1,?,?,?,?) ON CONFLICT(caller_id) DO UPDATE SET revision=1, enabled=1,
		max_active=excluded.max_active, max_queued=excluded.max_queued, allow_internet=excluded.allow_internet, gateway_json=excluded.gateway_json
		WHERE ? AND sandbox_callers.revision=0`, p.CallerID, p.MaxActive, p.MaxQueued, p.AllowInternet, string(gateway), importing)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return sandbox.ErrCallerConflict
	}
	return err
}

func insertCallerKey(ctx context.Context, q queryer, id string, digest [32]byte) (string, error) {
	keyID := uuid.NewString()
	result, err := q.ExecContext(ctx, `INSERT INTO sandbox_caller_keys(key_id, caller_id, digest) VALUES (?,?,?) ON CONFLICT(digest) DO NOTHING`, keyID, id, digest[:])
	if err != nil {
		return "", err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return "", sandbox.ErrCallerConflict
	}
	return keyID, err
}

func (s *Store) ChangeSandboxCaller(ctx context.Context, c sandbox.CallerChange) (sandbox.Caller, string, error) {
	var caller sandbox.Caller
	var keyID string
	err := s.withImmediateTx(ctx, func(q queryer) error {
		if c.Revision == 0 {
			if err := insertCaller(ctx, q, *c.Policy, false); err != nil {
				return err
			}
		} else {
			var revision int64
			err := q.QueryRowContext(ctx, `SELECT revision FROM sandbox_callers WHERE caller_id=?`, c.CallerID).Scan(&revision)
			if errors.Is(err, sql.ErrNoRows) {
				return sandbox.ErrNotFound
			}
			if err != nil {
				return err
			}
			if revision != c.Revision {
				return sandbox.ErrCallerConflict
			}
			if p := c.Policy; p != nil {
				gateway, err := json.Marshal(p.Gateway)
				if err != nil {
					return err
				}
				_, err = q.ExecContext(ctx, `UPDATE sandbox_callers SET revision=revision+1, enabled=?, max_active=?, max_queued=?, allow_internet=?, gateway_json=? WHERE caller_id=?`, c.Enabled, p.MaxActive, p.MaxQueued, p.AllowInternet, string(gateway), c.CallerID)
				if err != nil {
					return err
				}
			} else if _, err := q.ExecContext(ctx, `UPDATE sandbox_callers SET revision=revision+1 WHERE caller_id=?`, c.CallerID); err != nil {
				return err
			}
		}
		if c.AddDigest != nil {
			var err error
			keyID, err = insertCallerKey(ctx, q, c.CallerID, *c.AddDigest)
			if err != nil {
				return err
			}
		}
		if c.RevokeKeyID != "" {
			result, err := q.ExecContext(ctx, `DELETE FROM sandbox_caller_keys WHERE caller_id=? AND key_id=?`, c.CallerID, c.RevokeKeyID)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				return sandbox.ErrNotFound
			}
		}
		var err error
		caller, err = getCaller(ctx, q, c.CallerID)
		return err
	})
	return caller, keyID, err
}

func (s *Store) AuthenticateSandboxCaller(ctx context.Context, digest [32]byte) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT caller_id FROM sandbox_caller_keys JOIN sandbox_callers USING(caller_id) WHERE digest=? AND enabled=1`, digest[:]).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

const callerColumns = `caller_id, max_active, max_queued, allow_internet, gateway_json`

// Both admission and dequeue require an enabled identity with a live credential.
const eligibleCaller = `c.enabled = 1 AND EXISTS (SELECT 1 FROM sandbox_caller_keys k WHERE k.caller_id = c.caller_id)`

func scanCaller(row rowScanner, extra ...any) (sandbox.CallerPolicy, error) {
	var p sandbox.CallerPolicy
	var gateway sql.NullString
	if err := row.Scan(append([]any{&p.CallerID, &p.MaxActive, &p.MaxQueued, &p.AllowInternet, &gateway}, extra...)...); err != nil {
		return p, err
	}
	if gateway.Valid {
		if err := json.Unmarshal([]byte(gateway.String), &p.Gateway); err != nil {
			return p, fmt.Errorf("decode sandbox gateway policy: %w", err)
		}
		if p.Gateway != nil {
			slices.Sort(p.Gateway.Models)
		}
	}
	return p, p.Validate()
}

func activeCaller(ctx context.Context, q queryer, id string) (sandbox.CallerPolicy, error) {
	p, err := scanCaller(q.QueryRowContext(ctx, `SELECT `+callerColumns+` FROM sandbox_callers c WHERE caller_id=? AND `+eligibleCaller, id))
	if errors.Is(err, sql.ErrNoRows) {
		return sandbox.CallerPolicy{}, nil
	}
	if err != nil {
		return sandbox.CallerPolicy{}, sandbox.ErrUnavailable
	}
	return p, nil
}

func (s *Store) ActiveSandboxCaller(ctx context.Context, id string) (sandbox.CallerPolicy, error) {
	return activeCaller(ctx, s.db, id)
}

const selectCallers = `SELECT ` + callerColumns + `, enabled, revision,
	(SELECT json_group_array(key_id ORDER BY rowid) FROM sandbox_caller_keys k WHERE k.caller_id=c.caller_id)
	FROM sandbox_callers c WHERE revision>0`

func scanManagedCaller(row rowScanner) (sandbox.Caller, error) {
	var c sandbox.Caller
	var keys string
	p, err := scanCaller(row, &c.Enabled, &c.Revision, &keys)
	if err != nil {
		return c, err
	}
	c.CallerPolicy = p
	err = json.Unmarshal([]byte(keys), &c.KeyIDs)
	return c, err
}

func getCaller(ctx context.Context, q queryer, id string) (sandbox.Caller, error) {
	c, err := scanManagedCaller(q.QueryRowContext(ctx, selectCallers+` AND caller_id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, sandbox.ErrNotFound
	}
	return c, err
}

func (s *Store) GetSandboxCaller(ctx context.Context, id string) (sandbox.Caller, error) {
	return getCaller(ctx, s.db, id)
}

func (s *Store) ListSandboxCallers(ctx context.Context) ([]sandbox.Caller, error) {
	rows, err := s.db.QueryContext(ctx, selectCallers+` ORDER BY caller_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []sandbox.Caller{}
	for rows.Next() {
		c, err := scanManagedCaller(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
