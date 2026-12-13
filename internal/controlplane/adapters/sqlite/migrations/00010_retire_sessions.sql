-- +goose Up
-- CP metadata only: native Codex/Paseo history remains on worker PVCs.
DROP TABLE sessions;

-- +goose Down
-- Schema-only rollback; deleted session metadata cannot be recovered.
-- Production rollback restores a consistent pre-upgrade DB with matching images.
CREATE TABLE sessions (
    id TEXT PRIMARY KEY,
    container_id TEXT NOT NULL REFERENCES containers(id),
    thread_id TEXT,
    status TEXT NOT NULL DEFAULT 'pending',
    model TEXT,
    created_at TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at TEXT NOT NULL DEFAULT (datetime('now')),
    closed_at TEXT
);
CREATE INDEX idx_sessions_container ON sessions(container_id);
