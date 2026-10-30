-- +goose Up
CREATE TABLE executions (
    id TEXT PRIMARY KEY NOT NULL,
    caller_id TEXT NOT NULL,
    idempotency_key TEXT NOT NULL,
    request_hash TEXT NOT NULL,
    environment_name TEXT NOT NULL,
    environment_image TEXT NOT NULL,
    runtime_image TEXT NOT NULL,
    protocols TEXT NOT NULL,
    models TEXT NOT NULL,
    max_requests INTEGER NOT NULL CHECK (max_requests > 0),
    max_concurrent INTEGER NOT NULL CHECK (max_concurrent > 0),
    input_sha256 TEXT NOT NULL,
    input_bytes INTEGER NOT NULL CHECK (input_bytes >= 0),
    input_present INTEGER NOT NULL DEFAULT 1 CHECK (input_present IN (0, 1)),
    reserved_artifact_bytes INTEGER NOT NULL CHECK (reserved_artifact_bytes >= 0),
    state TEXT NOT NULL DEFAULT 'accepted' CHECK (state IN ('accepted', 'running', 'terminated')),
    created_at TEXT NOT NULL,
    terminated_at TEXT,
    term_source TEXT CHECK (term_source IN ('kubelet', 'wrapper', 'cp')),
    term_reason TEXT,
    exit_code INTEGER,
    term_signal TEXT,
    oom_killed INTEGER NOT NULL DEFAULT 0 CHECK (oom_killed IN (0, 1)),
    artifact_state TEXT NOT NULL DEFAULT 'unavailable' CHECK (artifact_state IN ('available', 'unavailable', 'expired')),
    artifact_reason TEXT NOT NULL DEFAULT 'not_collected',
    artifact_bytes INTEGER NOT NULL DEFAULT 0 CHECK (artifact_bytes >= 0),
    artifact_sha256 TEXT NOT NULL DEFAULT '',
    CHECK ((state = 'terminated') = (terminated_at IS NOT NULL AND term_source IS NOT NULL AND term_reason IS NOT NULL)),
    UNIQUE (caller_id, idempotency_key)
);
CREATE INDEX executions_state_idx ON executions (state);
CREATE INDEX executions_terminated_at_idx ON executions (terminated_at);

-- 终止事实一经写入不再改写：库层兜底，应用层的条件更新是第一道。
-- +goose StatementBegin
CREATE TRIGGER executions_termination_immutable
BEFORE UPDATE OF state, terminated_at, term_source, term_reason, exit_code, term_signal, oom_killed ON executions
WHEN OLD.state = 'terminated'
BEGIN
    SELECT RAISE(ABORT, 'execution termination fact is immutable');
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER executions_termination_immutable;
DROP TABLE executions;
