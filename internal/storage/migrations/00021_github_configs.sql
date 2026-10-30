-- +goose Up
-- 00020 is reserved by the independently developed #337 instruction feature.
CREATE TABLE github_configs (
 id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, account_id INTEGER NOT NULL,
 login TEXT NOT NULL, secret_name TEXT NOT NULL UNIQUE
);
CREATE TABLE container_github_configs (
 container_id TEXT PRIMARY KEY REFERENCES containers(id) ON DELETE CASCADE,
 config_id TEXT NOT NULL REFERENCES github_configs(id) ON DELETE RESTRICT
);
-- +goose Down
DROP TABLE container_github_configs;
DROP TABLE github_configs;
