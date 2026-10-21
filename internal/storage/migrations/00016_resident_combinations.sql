-- +goose Up
CREATE TABLE resident_candidate (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    combination_json TEXT NOT NULL CHECK (json_valid(combination_json))
);
CREATE TABLE resident_updates (
    container_id TEXT NOT NULL REFERENCES containers(id) ON DELETE CASCADE,
    idempotency_key TEXT NOT NULL,
    maintenance INTEGER NOT NULL,
    target_json TEXT NOT NULL,
    revision INTEGER NOT NULL,
    PRIMARY KEY (container_id, idempotency_key)
);

-- +goose Down
DROP TABLE resident_updates;
DROP TABLE resident_candidate;
