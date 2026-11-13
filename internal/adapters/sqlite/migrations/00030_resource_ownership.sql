-- +goose NO TRANSACTION
-- +goose Up
-- Rebuild only tables with global private-name constraints. NULL owners are
-- deliberately inaccessible until an explicit offline mapping is supplied.
PRAGMA foreign_keys=OFF;
BEGIN IMMEDIATE;
CREATE TABLE catalog_profiles_owned (
 id TEXT PRIMARY KEY, framework TEXT NOT NULL, name TEXT NOT NULL, data_json TEXT NOT NULL,
 updated_at TEXT NOT NULL DEFAULT (datetime('now')), upstream_alias TEXT,
 owner_user_id TEXT REFERENCES accounts(id)
);
INSERT INTO catalog_profiles_owned(id,framework,name,data_json,updated_at,upstream_alias) SELECT id,framework,name,data_json,updated_at,upstream_alias FROM catalog_profiles;
DROP TABLE catalog_profiles;
ALTER TABLE catalog_profiles_owned RENAME TO catalog_profiles;
CREATE UNIQUE INDEX catalog_owner_name ON catalog_profiles(COALESCE(owner_user_id,''),framework,name);
CREATE TABLE containers_owned (
 id TEXT PRIMARY KEY, name TEXT NOT NULL, framework TEXT NOT NULL, status TEXT NOT NULL,
 resources_json TEXT, catalog_profile_id TEXT REFERENCES catalog_profiles(id), config_json TEXT,
 desired_revision INTEGER NOT NULL DEFAULT 0, k8s_refs_json TEXT,
 created_at TEXT NOT NULL DEFAULT (datetime('now')), updated_at TEXT NOT NULL DEFAULT (datetime('now')),
 idempotency_key TEXT, create_request_hash TEXT, failure_reason TEXT,
 catalog_snapshot_json TEXT, disabled_release INTEGER NOT NULL DEFAULT 0 CHECK(disabled_release IN (0,1)),
 owner_user_id TEXT REFERENCES accounts(id)
);
INSERT INTO containers_owned(id,name,framework,status,resources_json,catalog_profile_id,config_json,desired_revision,k8s_refs_json,created_at,updated_at,idempotency_key,create_request_hash,failure_reason,catalog_snapshot_json,disabled_release)
SELECT id,name,framework,status,resources_json,catalog_profile_id,config_json,desired_revision,k8s_refs_json,created_at,updated_at,idempotency_key,create_request_hash,failure_reason,catalog_snapshot_json,disabled_release FROM containers;
DROP TABLE containers;
ALTER TABLE containers_owned RENAME TO containers;
CREATE INDEX idx_containers_status ON containers(status);
CREATE UNIQUE INDEX container_owner_name ON containers(COALESCE(owner_user_id,''),name);
CREATE UNIQUE INDEX idx_containers_idempotency_key ON containers(COALESCE(owner_user_id,''),idempotency_key) WHERE idempotency_key IS NOT NULL;
CREATE TABLE omp_configs_owned (
 id TEXT PRIMARY KEY, name TEXT NOT NULL, config_yaml TEXT NOT NULL, models_yaml TEXT NOT NULL,
 version INTEGER NOT NULL DEFAULT 1 CHECK(version>0), created_at TEXT NOT NULL DEFAULT(datetime('now')),
 updated_at TEXT NOT NULL DEFAULT(datetime('now')), owner_user_id TEXT REFERENCES accounts(id)
);
INSERT INTO omp_configs_owned(id,name,config_yaml,models_yaml,version,created_at,updated_at) SELECT id,name,config_yaml,models_yaml,version,created_at,updated_at FROM omp_configs;
DROP TABLE omp_configs;
ALTER TABLE omp_configs_owned RENAME TO omp_configs;
CREATE UNIQUE INDEX omp_owner_name ON omp_configs(COALESCE(owner_user_id,''),name);
CREATE TABLE github_configs_owned (
 id TEXT PRIMARY KEY, name TEXT NOT NULL, account_id INTEGER NOT NULL, login TEXT NOT NULL,
 secret_name TEXT NOT NULL UNIQUE, owner_user_id TEXT UNIQUE REFERENCES accounts(id)
);
INSERT INTO github_configs_owned(id,name,account_id,login,secret_name) SELECT id,name,account_id,login,secret_name FROM github_configs;
DROP TABLE github_configs;
ALTER TABLE github_configs_owned RENAME TO github_configs;
CREATE TABLE lark_configs_owned (
 id TEXT PRIMARY KEY, name TEXT NOT NULL, app_id TEXT NOT NULL, brand TEXT NOT NULL CHECK(brand IN ('feishu','lark')),
 owner_user_id TEXT REFERENCES accounts(id)
);
INSERT INTO lark_configs_owned(id,name,app_id,brand) SELECT id,name,app_id,brand FROM lark_configs;
DROP TABLE lark_configs;
ALTER TABLE lark_configs_owned RENAME TO lark_configs;
CREATE UNIQUE INDEX lark_owner_app ON lark_configs(COALESCE(owner_user_id,''),app_id);
-- +goose StatementBegin
CREATE TRIGGER lark_app_identity BEFORE UPDATE OF app_id,brand ON lark_configs
WHEN NEW.app_id != OLD.app_id OR NEW.brand != OLD.brand
BEGIN SELECT RAISE(ABORT, 'Lark application identity is immutable'); END;
-- +goose StatementEnd
ALTER TABLE skills ADD COLUMN owner_user_id TEXT REFERENCES accounts(id);
ALTER TABLE skill_templates ADD COLUMN owner_user_id TEXT REFERENCES accounts(id);
ALTER TABLE instructions ADD COLUMN owner_user_id TEXT REFERENCES accounts(id);
ALTER TABLE mcp_sources ADD COLUMN owner_user_id TEXT REFERENCES accounts(id);
ALTER TABLE plugin_sources ADD COLUMN owner_user_id TEXT REFERENCES accounts(id);
DROP INDEX plugin_sources_agent_url;
CREATE UNIQUE INDEX plugin_sources_agent_url ON plugin_sources(COALESCE(owner_user_id,''),agent,lower(json_extract(document,'$.url')));
COMMIT;
PRAGMA foreign_keys=ON;

-- +goose Down
-- Restore a consistent pre-cutover backup; ownership cannot be safely discarded.
SELECT 1;
