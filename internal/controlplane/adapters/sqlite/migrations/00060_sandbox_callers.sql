-- +goose Up
-- Empty import is final too. Sandbox can be enabled long after schema upgrade.
CREATE TABLE sandbox_caller_bootstrap (
    initialized INTEGER PRIMARY KEY CHECK (initialized = 1)
);

CREATE TABLE sandbox_callers (
    caller_id TEXT PRIMARY KEY NOT NULL,
    revision INTEGER NOT NULL CHECK (revision >= 0),
    enabled INTEGER NOT NULL CHECK (enabled IN (0, 1)),
    max_active INTEGER NOT NULL CHECK (max_active >= 0),
    max_queued INTEGER NOT NULL CHECK (max_queued >= 0),
    allow_internet INTEGER NOT NULL CHECK (allow_internet IN (0, 1)),
    gateway_json TEXT,
    CHECK (revision > 0 OR enabled = 0)
);

-- Revision zero reserves legacy owners until the one-time import identifies them.
INSERT INTO sandbox_callers (caller_id, revision, enabled, max_active, max_queued, allow_internet)
SELECT DISTINCT caller_id, 0, 0, 0, 0, 0 FROM sandboxes;

CREATE TABLE sandbox_caller_keys (
    key_id TEXT PRIMARY KEY NOT NULL,
    caller_id TEXT NOT NULL REFERENCES sandbox_callers(caller_id),
    digest BLOB NOT NULL UNIQUE CHECK (length(digest) = 32)
);
CREATE INDEX sandbox_caller_keys_owner ON sandbox_caller_keys(caller_id);

-- +goose Down
DROP TABLE sandbox_caller_keys;
DROP TABLE sandbox_callers;
DROP TABLE sandbox_caller_bootstrap;
