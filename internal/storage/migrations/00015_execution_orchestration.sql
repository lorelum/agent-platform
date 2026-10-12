-- +goose Up
ALTER TABLE executions ADD COLUMN call_snapshot TEXT NOT NULL DEFAULT '{}';
ALTER TABLE executions ADD COLUMN dependencies TEXT NOT NULL DEFAULT '[]';
ALTER TABLE executions ADD COLUMN cp_image TEXT NOT NULL DEFAULT '';
ALTER TABLE executions ADD COLUMN creation_started INTEGER NOT NULL DEFAULT 0;
ALTER TABLE executions ADD COLUMN token_sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE executions ADD COLUMN gateway_instance TEXT NOT NULL DEFAULT '';
ALTER TABLE executions ADD COLUMN pod_uid TEXT NOT NULL DEFAULT '';
ALTER TABLE executions ADD COLUMN secret_uid TEXT NOT NULL DEFAULT '';
ALTER TABLE executions ADD COLUMN resources_cleaned INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE executions DROP COLUMN resources_cleaned;
ALTER TABLE executions DROP COLUMN secret_uid;
ALTER TABLE executions DROP COLUMN pod_uid;
ALTER TABLE executions DROP COLUMN gateway_instance;
ALTER TABLE executions DROP COLUMN token_sha256;
ALTER TABLE executions DROP COLUMN creation_started;
ALTER TABLE executions DROP COLUMN cp_image;
ALTER TABLE executions DROP COLUMN dependencies;
ALTER TABLE executions DROP COLUMN call_snapshot;
