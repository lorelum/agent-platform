-- +goose Up
CREATE TABLE plugin_sources (
    id TEXT PRIMARY KEY,
    agent TEXT NOT NULL CHECK (agent IN ('codex', 'omp')),
    revision INTEGER NOT NULL,
    document TEXT NOT NULL
);

-- +goose Down
DROP TABLE plugin_sources;
