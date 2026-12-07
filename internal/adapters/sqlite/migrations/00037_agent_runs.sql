-- +goose Up
CREATE TABLE agent_run_definitions (
    owner_user_id TEXT NOT NULL REFERENCES accounts(id),
    definition_id TEXT NOT NULL,
    revision INTEGER NOT NULL CHECK (revision > 0),
    model TEXT NOT NULL,
    system_instructions TEXT NOT NULL,
    content_id TEXT NOT NULL,
    PRIMARY KEY (owner_user_id, definition_id, revision)
);

CREATE TABLE agent_runs (
    id TEXT PRIMARY KEY,
    conversation_id TEXT NOT NULL UNIQUE,
    owner_user_id TEXT NOT NULL REFERENCES accounts(id),
    request_key TEXT NOT NULL,
    worker_id TEXT NOT NULL,
    definition_id TEXT NOT NULL,
    input TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'accepted' CHECK (status IN ('accepted','dispatching','running','succeeded','failed','unknown')),
    revision INTEGER,
    pod_uid TEXT NOT NULL DEFAULT '',
    report TEXT NOT NULL DEFAULT '',
    failure TEXT NOT NULL DEFAULT '',
    accepted_at INTEGER NOT NULL DEFAULT (unixepoch()),
    dispatch_at INTEGER,
    UNIQUE (owner_user_id, request_key),
    FOREIGN KEY (owner_user_id, definition_id, revision) REFERENCES agent_run_definitions(owner_user_id, definition_id, revision)
);
CREATE INDEX agent_runs_pending ON agent_runs (accepted_at, id) WHERE status IN ('accepted','dispatching','running');

-- +goose Down
DROP TABLE agent_runs;
DROP TABLE agent_run_definitions;
