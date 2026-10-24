-- +goose Up
-- OMP shared configuration profiles and per-instance applied snapshots (ADR 0029).
-- Ordinary storage holds only YAML text with credentials replaced by the redaction
-- sentinel. Credential values live exclusively in cluster Secrets; models_sha256
-- is the hash of the exact accepted plaintext bytes and is verified on recovery.
CREATE TABLE omp_configs (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL UNIQUE,
    config_yaml TEXT NOT NULL,
    models_yaml TEXT NOT NULL,
    version     INTEGER NOT NULL DEFAULT 1 CHECK (version > 0),
    created_at  TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at  TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE TABLE container_omp_configs (
    container_id  TEXT PRIMARY KEY REFERENCES containers(id) ON DELETE CASCADE,
    config_id     TEXT NOT NULL REFERENCES omp_configs(id) ON DELETE RESTRICT,
    version       INTEGER NOT NULL CHECK (version > 0),
    config_yaml   TEXT NOT NULL,
    models_yaml   TEXT NOT NULL,
    config_sha256 TEXT NOT NULL,
    models_sha256 TEXT NOT NULL,
    applied_at    TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at    TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE INDEX idx_container_omp_configs_config ON container_omp_configs(config_id);

-- +goose Down
DROP TABLE container_omp_configs;
DROP TABLE omp_configs;
