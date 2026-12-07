-- +goose Up
CREATE TABLE agent_event_rules (
    id TEXT PRIMARY KEY,
    owner_user_id TEXT NOT NULL REFERENCES accounts(id),
    worker_id TEXT NOT NULL,
    definition_id TEXT NOT NULL,
    enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
    requires_report INTEGER NOT NULL CHECK(requires_report IN (0,1)),
    source TEXT NOT NULL,
    event_type TEXT NOT NULL,
    input_template TEXT NOT NULL
);
CREATE INDEX agent_event_rules_owner ON agent_event_rules(owner_user_id,id);
CREATE TABLE agent_schedules (
    id TEXT PRIMARY KEY,
    owner_user_id TEXT NOT NULL REFERENCES accounts(id),
    worker_id TEXT NOT NULL,
    definition_id TEXT NOT NULL,
    enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
    requires_report INTEGER NOT NULL CHECK(requires_report IN (0,1)),
    input TEXT NOT NULL,
    cron TEXT NOT NULL,
    timezone TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    next_due INTEGER,
    CHECK ((next_due IS NULL) = (enabled = 0))
);
CREATE INDEX agent_schedules_owner ON agent_schedules(owner_user_id,id);
CREATE INDEX agent_schedules_due ON agent_schedules(next_due,id) WHERE enabled=1;
CREATE TABLE agent_triggers (
    seq INTEGER PRIMARY KEY,
    owner_user_id TEXT NOT NULL REFERENCES accounts(id),
    rule_id TEXT REFERENCES agent_event_rules(id),
    schedule_id TEXT REFERENCES agent_schedules(id),
    source TEXT NOT NULL,
    event_id TEXT,
    scheduled_at INTEGER,
    payload_sha256 TEXT,
    run_id TEXT UNIQUE REFERENCES agent_runs(id),
    receipt TEXT NOT NULL,
    CHECK ((rule_id IS NOT NULL AND event_id IS NOT NULL AND payload_sha256 IS NOT NULL AND schedule_id IS NULL AND scheduled_at IS NULL)
        OR (schedule_id IS NOT NULL AND scheduled_at IS NOT NULL AND rule_id IS NULL AND event_id IS NULL AND payload_sha256 IS NULL))
);
CREATE UNIQUE INDEX agent_triggers_event ON agent_triggers(owner_user_id,rule_id,source,event_id) WHERE rule_id IS NOT NULL;
CREATE UNIQUE INDEX agent_triggers_due ON agent_triggers(schedule_id,scheduled_at) WHERE schedule_id IS NOT NULL;
CREATE INDEX agent_triggers_rule_history ON agent_triggers(owner_user_id,rule_id,seq) WHERE rule_id IS NOT NULL;
CREATE INDEX agent_triggers_schedule_history ON agent_triggers(owner_user_id,schedule_id,seq) WHERE schedule_id IS NOT NULL;

-- +goose Down
CREATE TEMP TABLE restore_pre_479_backup_to_downgrade (required INTEGER CHECK(required=0));
INSERT INTO restore_pre_479_backup_to_downgrade VALUES (1);
