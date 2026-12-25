-- +goose Up
CREATE TABLE sandbox_execs (
    exec_id TEXT PRIMARY KEY,
    sandbox_id TEXT NOT NULL REFERENCES sandboxes(id) ON DELETE CASCADE,
    caller_id TEXT NOT NULL,
    op_key TEXT NOT NULL,
    request_fingerprint TEXT NOT NULL,
    cwd TEXT NOT NULL,
    timeout_seconds INTEGER NOT NULL,
    inject_gateway INTEGER NOT NULL DEFAULT 0 CHECK (inject_gateway IN (0, 1)),
    status TEXT NOT NULL CHECK (status IN ('starting','running','succeeded','failed','timed_out','cancelled','not_started','unknown','lost')),
    source TEXT NOT NULL DEFAULT 'sandbox',
    exit_code INTEGER,
    signal INTEGER,
    timed_out INTEGER NOT NULL DEFAULT 0 CHECK (timed_out IN (0, 1)),
    terminated_by TEXT,
    stdout_bytes INTEGER NOT NULL DEFAULT 0,
    stdout_retained_bytes INTEGER NOT NULL DEFAULT 0,
    stdout_truncated INTEGER NOT NULL DEFAULT 0 CHECK (stdout_truncated IN (0, 1)),
    stderr_bytes INTEGER NOT NULL DEFAULT 0,
    stderr_retained_bytes INTEGER NOT NULL DEFAULT 0,
    stderr_truncated INTEGER NOT NULL DEFAULT 0 CHECK (stderr_truncated IN (0, 1)),
    reap_clean INTEGER CHECK (reap_clean IS NULL OR reap_clean IN (0, 1)),
    dispatch_confirmed INTEGER NOT NULL DEFAULT 0 CHECK (dispatch_confirmed IN (0, 1)),
    converge_deadline_at TEXT,
    created_at TEXT NOT NULL,
    started_at TEXT,
    finished_at TEXT,
    error_code TEXT,
    updated_at TEXT NOT NULL,
    UNIQUE(sandbox_id, op_key)
);

CREATE UNIQUE INDEX idx_sandbox_execs_one_unconfirmed_per_sandbox
    ON sandbox_execs(sandbox_id) WHERE dispatch_confirmed = 0 AND status IN ('starting', 'unknown');
CREATE INDEX idx_sandbox_execs_sandbox_nonterminal
    ON sandbox_execs(sandbox_id, created_at, exec_id) WHERE status IN ('starting', 'running', 'unknown');

-- +goose Down
DROP INDEX IF EXISTS idx_sandbox_execs_sandbox_nonterminal;
DROP INDEX IF EXISTS idx_sandbox_execs_one_unconfirmed_per_sandbox;
DROP TABLE IF EXISTS sandbox_execs;
