-- +goose Up
-- Empty means use the SDK default. Historical definitions retain their content IDs.
ALTER TABLE agent_run_definitions ADD COLUMN thinking_level TEXT NOT NULL DEFAULT '';

-- +goose Down
-- Older binaries cannot execute a bound revision with an explicit thinking level.
CREATE TEMP TABLE restore_pre_46_backup_to_downgrade (required INTEGER CHECK(required=0));
INSERT INTO restore_pre_46_backup_to_downgrade SELECT 1 FROM agent_run_definitions WHERE thinking_level<>'' LIMIT 1;
DROP TABLE restore_pre_46_backup_to_downgrade;
ALTER TABLE agent_run_definitions DROP COLUMN thinking_level;
