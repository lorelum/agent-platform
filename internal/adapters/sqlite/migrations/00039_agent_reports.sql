-- +goose Up
ALTER TABLE agent_run_definitions ADD COLUMN tools TEXT NOT NULL DEFAULT '[]';
ALTER TABLE agent_run_definitions ADD COLUMN tool_policies TEXT NOT NULL DEFAULT '{}';

ALTER TABLE agent_run_controls RENAME TO agent_run_controls_v477;
ALTER TABLE agent_runs RENAME TO agent_runs_v477;
CREATE TABLE agent_runs (
    id TEXT PRIMARY KEY,
    conversation_id TEXT NOT NULL REFERENCES agent_conversations(id),
    owner_user_id TEXT NOT NULL REFERENCES accounts(id),
    request_key TEXT NOT NULL,
    worker_id TEXT NOT NULL,
    definition_id TEXT NOT NULL,
    input TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'accepted' CHECK (status IN ('accepted','dispatching','running','succeeded','failed','unknown','cancelled')),
    revision INTEGER,
    pod_uid TEXT NOT NULL DEFAULT '',
    report TEXT NOT NULL DEFAULT '',
    failure TEXT NOT NULL DEFAULT '',
    accepted_at INTEGER NOT NULL DEFAULT (unixepoch()),
    dispatch_at INTEGER,
    source TEXT NOT NULL DEFAULT 'api' CHECK (source IN ('api','manual','continuation','trigger')),
    previous_run_id TEXT NOT NULL DEFAULT '',
    worker_cursor INTEGER NOT NULL DEFAULT 0,
    volume_uid TEXT NOT NULL DEFAULT '',
    mode TEXT NOT NULL DEFAULT 'unattended' CHECK (mode IN ('interactive','unattended')),
    FOREIGN KEY (owner_user_id, definition_id, revision) REFERENCES agent_run_definitions(owner_user_id, definition_id, revision)
);
INSERT INTO agent_runs (rowid,id,conversation_id,owner_user_id,request_key,worker_id,definition_id,input,status,revision,pod_uid,report,failure,accepted_at,dispatch_at,source,previous_run_id,worker_cursor,mode)
    SELECT rowid,id,conversation_id,owner_user_id,request_key,worker_id,definition_id,input,status,revision,pod_uid,report,failure,accepted_at,dispatch_at,source,previous_run_id,worker_cursor,
    CASE WHEN source IN ('manual','continuation') THEN 'interactive' ELSE 'unattended' END FROM agent_runs_v477;
CREATE TABLE agent_run_controls (
    run_id TEXT NOT NULL REFERENCES agent_runs(id),
    message_id TEXT NOT NULL,
    fingerprint TEXT NOT NULL,
    PRIMARY KEY (run_id,message_id)
) WITHOUT ROWID;
INSERT INTO agent_run_controls SELECT * FROM agent_run_controls_v477;
DROP TABLE agent_run_controls_v477;
DROP TABLE agent_runs_v477;
CREATE UNIQUE INDEX agent_runs_api_key ON agent_runs(owner_user_id,request_key) WHERE source='api';
CREATE UNIQUE INDEX agent_runs_manual_key ON agent_runs(owner_user_id,worker_id,request_key) WHERE source='manual';
CREATE UNIQUE INDEX agent_runs_continuation_key ON agent_runs(conversation_id,request_key) WHERE source='continuation';
CREATE UNIQUE INDEX agent_runs_active ON agent_runs(conversation_id) WHERE status IN ('accepted','dispatching','running');
CREATE INDEX agent_runs_conversation ON agent_runs(conversation_id);
CREATE INDEX agent_runs_pending ON agent_runs(accepted_at,id) WHERE status IN ('accepted','dispatching','running');
CREATE TABLE agent_run_artifacts (
    run_id TEXT NOT NULL REFERENCES agent_runs(id),
    artifact_id TEXT NOT NULL,
    name TEXT NOT NULL,
    size INTEGER NOT NULL,
    sha256 TEXT NOT NULL,
    PRIMARY KEY (run_id,artifact_id)
) WITHOUT ROWID;

-- +goose Down
CREATE TEMP TABLE restore_pre_479_backup_to_downgrade (required INTEGER CHECK(required=0));
INSERT INTO restore_pre_479_backup_to_downgrade VALUES (1);
