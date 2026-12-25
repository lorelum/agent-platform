-- +goose Up
CREATE TABLE sandbox_uploads (
    sandbox_id TEXT NOT NULL REFERENCES sandboxes(id) ON DELETE CASCADE,
    caller_id TEXT NOT NULL,
    upload_key TEXT NOT NULL,
    attempt_id TEXT NOT NULL,
    request_fingerprint TEXT NOT NULL,
    mode TEXT NOT NULL CHECK (mode IN ('directory','file')),
    target TEXT NOT NULL,
    content_sha256 TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('starting','committed','failed','unknown')),
    source TEXT,
    compressed_bytes INTEGER NOT NULL DEFAULT 0,
    uncompressed_bytes INTEGER NOT NULL DEFAULT 0,
    entry_count INTEGER NOT NULL DEFAULT 0,
    upload_deadline_at TEXT NOT NULL,
    committed_at TEXT,
    error_code TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (sandbox_id, upload_key)
);

CREATE UNIQUE INDEX idx_sandbox_uploads_one_pending_per_sandbox
    ON sandbox_uploads(sandbox_id) WHERE status IN ('starting', 'unknown');
CREATE INDEX idx_sandbox_uploads_pending_deadline
    ON sandbox_uploads(status, upload_deadline_at) WHERE status IN ('starting', 'unknown');

-- +goose Down
DROP INDEX IF EXISTS idx_sandbox_uploads_pending_deadline;
DROP INDEX IF EXISTS idx_sandbox_uploads_one_pending_per_sandbox;
DROP TABLE IF EXISTS sandbox_uploads;
