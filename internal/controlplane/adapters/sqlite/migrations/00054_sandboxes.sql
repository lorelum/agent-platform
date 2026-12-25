-- +goose Up
CREATE TABLE sandboxes (
    id TEXT PRIMARY KEY,
    caller_id TEXT NOT NULL,
    create_key TEXT NOT NULL,
    request_fingerprint TEXT NOT NULL,
    creation_id TEXT NOT NULL,
    request_defaults_json TEXT NOT NULL,
    template_name TEXT NOT NULL,
    network TEXT NOT NULL,
    resource_profile TEXT NOT NULL,
    template_snapshot_json TEXT NOT NULL,
    template_env_json TEXT NOT NULL DEFAULT '{}',
    labels_json TEXT NOT NULL DEFAULT '{}',
    queue_timeout_seconds INTEGER NOT NULL,
    provisioning_timeout_seconds INTEGER NOT NULL,
    idle_timeout_seconds INTEGER NOT NULL,
    ttl_seconds INTEGER NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('queued','provisioning','ready','terminating','terminated','cancelled')),
    termination_reason TEXT,
    write_fenced INTEGER NOT NULL DEFAULT 0 CHECK (write_fenced IN (0, 1)),
    created_at TEXT NOT NULL,
    queue_deadline_at TEXT NOT NULL,
    dequeued_at TEXT,
    provisioning_deadline_at TEXT,
    ready_at TEXT,
    deadline_at TEXT,
    cancel_requested_at TEXT,
    terminated_at TEXT,
    cleaned_at TEXT,
    retention_expires_at TEXT,
    secret_name TEXT NOT NULL,
    secret_uid TEXT,
    secret_op TEXT NOT NULL DEFAULT 'never_started' CHECK (secret_op IN ('never_started','unknown','succeeded','rejected')),
    secret_cleaned INTEGER NOT NULL DEFAULT 0 CHECK (secret_cleaned IN (0, 1)),
    pod_name TEXT NOT NULL,
    pod_uid TEXT,
    pod_op TEXT NOT NULL DEFAULT 'never_started' CHECK (pod_op IN ('never_started','unknown','succeeded','rejected')),
    pod_cleaned INTEGER NOT NULL DEFAULT 0 CHECK (pod_cleaned IN (0, 1)),
    unresolved_since TEXT,
    unresolved_detail TEXT,
    updated_at TEXT NOT NULL,
    UNIQUE(caller_id, create_key)
);

CREATE INDEX idx_sandboxes_caller_created ON sandboxes(caller_id, created_at, id);
CREATE INDEX idx_sandboxes_state_created ON sandboxes(state, created_at, id);
CREATE INDEX idx_sandboxes_retention ON sandboxes(retention_expires_at) WHERE retention_expires_at IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS idx_sandboxes_retention;
DROP INDEX IF EXISTS idx_sandboxes_state_created;
DROP INDEX IF EXISTS idx_sandboxes_caller_created;
DROP TABLE IF EXISTS sandboxes;
