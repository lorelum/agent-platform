-- +goose Up
CREATE TABLE agent_run_releases (
    worker_id TEXT PRIMARY KEY,
    pod_uid TEXT NOT NULL
) WITHOUT ROWID;

-- +goose Down
CREATE TEMP TABLE restore_pre_479_backup_to_downgrade (required INTEGER CHECK(required=0));
INSERT INTO restore_pre_479_backup_to_downgrade VALUES (1);
