-- +goose Up
ALTER TABLE agent_run_definitions ADD COLUMN native_tools TEXT NOT NULL DEFAULT '[]';

-- +goose Down
-- Downgrading an active v2 database requires restoring its pre-v2 backup.
CREATE TEMP TABLE restore_pre_profile_v2_backup_to_downgrade (required INTEGER CHECK(required=0));
INSERT INTO restore_pre_profile_v2_backup_to_downgrade
SELECT 1 WHERE EXISTS (SELECT 1 FROM agent_run_definitions WHERE runtime_version='ap-custom/v2');
DROP TABLE restore_pre_profile_v2_backup_to_downgrade;
ALTER TABLE agent_run_definitions DROP COLUMN native_tools;
