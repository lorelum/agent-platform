-- +goose Up
CREATE TABLE mcp_sources (
    id TEXT PRIMARY KEY,
    revision INTEGER NOT NULL,
    secret_digest TEXT NOT NULL,
    document TEXT NOT NULL
);
CREATE TABLE container_mcp (
    container_id TEXT PRIMARY KEY REFERENCES containers(id) ON DELETE CASCADE,
    revision INTEGER NOT NULL,
    document TEXT NOT NULL
);

-- +goose Down
DROP TABLE container_mcp;
DROP TABLE mcp_sources;
