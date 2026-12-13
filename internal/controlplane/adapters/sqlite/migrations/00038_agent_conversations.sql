-- +goose Up
CREATE TABLE agent_conversations (
    id TEXT PRIMARY KEY,
    owner_user_id TEXT NOT NULL REFERENCES accounts(id),
    worker_id TEXT NOT NULL,
    definition_id TEXT NOT NULL,
    workspace_id TEXT NOT NULL DEFAULT '',
    discovery_revision INTEGER NOT NULL UNIQUE
);
CREATE INDEX agent_conversations_worker ON agent_conversations(worker_id, owner_user_id, discovery_revision);
INSERT INTO agent_conversations (id,owner_user_id,worker_id,definition_id,discovery_revision)
    SELECT conversation_id,owner_user_id,worker_id,definition_id,rowid FROM agent_runs;

ALTER TABLE agent_runs RENAME TO agent_runs_v475;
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
    source TEXT NOT NULL DEFAULT 'api' CHECK (source IN ('api','manual','continuation')),
    previous_run_id TEXT NOT NULL DEFAULT '',
    worker_cursor INTEGER NOT NULL DEFAULT 0,
    FOREIGN KEY (owner_user_id, definition_id, revision) REFERENCES agent_run_definitions(owner_user_id, definition_id, revision)
);
INSERT INTO agent_runs (id,conversation_id,owner_user_id,request_key,worker_id,definition_id,input,status,revision,pod_uid,report,failure,accepted_at,dispatch_at)
    SELECT id,conversation_id,owner_user_id,request_key,worker_id,definition_id,input,status,revision,pod_uid,report,failure,accepted_at,dispatch_at FROM agent_runs_v475;
DROP TABLE agent_runs_v475;
CREATE UNIQUE INDEX agent_runs_api_key ON agent_runs(owner_user_id,request_key) WHERE source='api';
CREATE UNIQUE INDEX agent_runs_manual_key ON agent_runs(owner_user_id,worker_id,request_key) WHERE source='manual';
CREATE UNIQUE INDEX agent_runs_continuation_key ON agent_runs(conversation_id,request_key) WHERE source='continuation';
CREATE UNIQUE INDEX agent_runs_active ON agent_runs(conversation_id) WHERE status IN ('accepted','dispatching','running');
CREATE INDEX agent_runs_conversation ON agent_runs(conversation_id);
CREATE INDEX agent_runs_pending ON agent_runs(accepted_at,id) WHERE status IN ('accepted','dispatching','running');

CREATE TABLE agent_conversation_events (
    conversation_id TEXT NOT NULL REFERENCES agent_conversations(id),
    seq INTEGER NOT NULL,
    event TEXT NOT NULL,
    PRIMARY KEY (conversation_id,seq)
) WITHOUT ROWID;
INSERT INTO agent_conversation_events (conversation_id,seq,event)
    SELECT conversation_id, 1, json_object('seq',1,'runId',id,'type','user','id',id,'text',input) FROM agent_runs;
INSERT INTO agent_conversation_events (conversation_id,seq,event)
    SELECT conversation_id,2,json_object('seq',2,'runId',id,'type','assistant','id',id||':report','text',report) FROM agent_runs WHERE report<>'';
INSERT INTO agent_conversation_events (conversation_id,seq,event)
    SELECT conversation_id,2+(report<>''),json_patch(json_object('seq',2+(report<>''),'runId',id,'type','run','id',id,'status',status),
      CASE WHEN revision IS NULL THEN '{}' ELSE json_object('revision',revision) END) FROM agent_runs;

CREATE TABLE agent_run_controls (
    run_id TEXT NOT NULL REFERENCES agent_runs(id),
    message_id TEXT NOT NULL,
    fingerprint TEXT NOT NULL,
    PRIMARY KEY (run_id,message_id)
) WITHOUT ROWID;

-- +goose Down
CREATE TEMP TABLE restore_pre_upgrade_backup_to_downgrade (required INTEGER CHECK(required=0));
INSERT INTO restore_pre_upgrade_backup_to_downgrade VALUES (1);
