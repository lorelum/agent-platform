
-- +goose Up
-- M2-a1 storage v2：DB 保存控制面期望态/登记信息，Kubernetes 保存实态。
-- 迁移前先校验旧数据；任何校验失败都应由 goose 事务回滚，保留 v1 表和数据。

CREATE TEMP TABLE migration_v2_status_check (
    status TEXT NOT NULL CHECK (status IN ('created', 'running', 'stopped', 'recycled'))
);
INSERT INTO migration_v2_status_check (status)
SELECT status FROM agents;
DROP TABLE migration_v2_status_check;

CREATE TEMP TABLE migration_v2_name_check (
    name TEXT NOT NULL UNIQUE
);
INSERT INTO migration_v2_name_check (name)
SELECT name FROM agents;
DROP TABLE migration_v2_name_check;

-- 先建被引用表，再建引用它的 containers。
CREATE TABLE catalog_profiles (
    id         TEXT PRIMARY KEY,
    framework  TEXT NOT NULL,
    name       TEXT NOT NULL,
    data_json  TEXT NOT NULL,
    updated_at TEXT NOT NULL DEFAULT (datetime('now')),
    UNIQUE(framework, name)
);

CREATE TABLE containers (
    id                 TEXT PRIMARY KEY,
    name               TEXT NOT NULL UNIQUE,
    framework          TEXT NOT NULL,
    status             TEXT NOT NULL,
    resources_json     TEXT,
    catalog_profile_id TEXT REFERENCES catalog_profiles(id),
    config_json        TEXT,
    desired_revision   INTEGER NOT NULL DEFAULT 0,
    k8s_refs_json      TEXT,
    created_at         TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at         TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE INDEX idx_containers_status ON containers(status);

CREATE TABLE tasks (
    id           TEXT PRIMARY KEY,
    status       TEXT NOT NULL,
    payload_json TEXT,
    created_at   TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at   TEXT NOT NULL DEFAULT (datetime('now'))
);

CREATE TABLE audit_logs (
    id          TEXT PRIMARY KEY,
    who         TEXT NOT NULL,
    action      TEXT NOT NULL,
    target      TEXT NOT NULL,
    detail_json TEXT,
    created_at  TEXT NOT NULL DEFAULT (datetime('now'))
);

-- +goose StatementBegin
CREATE TRIGGER audit_logs_no_update BEFORE UPDATE ON audit_logs
BEGIN
    SELECT RAISE(ABORT, 'audit_logs is append-only');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER audit_logs_no_delete BEFORE DELETE ON audit_logs
BEGIN
    SELECT RAISE(ABORT, 'audit_logs is append-only');
END;
-- +goose StatementEnd

-- agents → containers：旧 status 映射到 a1 基础词汇；旧 k8s_worker 只能恢复为 partial refs。
INSERT INTO containers (
    id, name, framework, status, resources_json, catalog_profile_id,
    config_json, desired_revision, k8s_refs_json, created_at, updated_at
)
SELECT
    id,
    name,
    framework,
    CASE status
        WHEN 'created'  THEN 'creating'
        WHEN 'running'  THEN 'running'
        WHEN 'stopped'  THEN 'released'
        WHEN 'recycled' THEN 'released'
    END,
    NULL,
    NULL,
    NULL,
    0,
    CASE
        WHEN k8s_worker IS NULL OR k8s_worker = '' THEN NULL
        ELSE json_object(
            'deployment', k8s_worker,
            'complete', json('false'),
            'source', 'v1-migration'
        )
    END,
    created_at,
    updated_at
FROM agents;

CREATE TABLE sessions_new (
    id           TEXT PRIMARY KEY,
    container_id TEXT NOT NULL REFERENCES containers(id),
    thread_id    TEXT,
    status       TEXT NOT NULL DEFAULT 'pending',
    model        TEXT,
    created_at   TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at   TEXT NOT NULL DEFAULT (datetime('now')),
    closed_at    TEXT
);

INSERT INTO sessions_new (
    id, container_id, thread_id, status, model, created_at, updated_at, closed_at
)
SELECT id, agent_id, thread_id, status, NULL, created_at, updated_at, NULL
FROM sessions;

DROP TABLE sessions;
ALTER TABLE sessions_new RENAME TO sessions;
CREATE INDEX idx_sessions_container ON sessions(container_id);

DROP TABLE agents;
-- D-08 决定不保留 v1 skills 空壳：skills 不属于 v2 领域模型，存量数据随迁移丢弃。
DROP TABLE IF EXISTS skills;

-- +goose Down
-- 仅用于开发环境；生产回滚使用数据库备份/快照恢复。
CREATE TABLE agents (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL,
    framework   TEXT NOT NULL,
    status      TEXT NOT NULL DEFAULT 'created',
    k8s_worker  TEXT,
    created_at  TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at  TEXT NOT NULL DEFAULT (datetime('now'))
);

INSERT INTO agents (id, name, framework, status, k8s_worker, created_at, updated_at)
SELECT
    id,
    name,
    framework,
    CASE
        WHEN status = 'creating' THEN 'created'
        WHEN status = 'running'  THEN 'running'
        ELSE 'stopped'
    END,
    json_extract(k8s_refs_json, '$.deployment'),
    created_at,
    updated_at
FROM containers;

CREATE TABLE sessions_v1 (
    id         TEXT PRIMARY KEY,
    agent_id   TEXT NOT NULL REFERENCES agents(id),
    status     TEXT NOT NULL DEFAULT 'pending',
    thread_id  TEXT,
    created_at TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at TEXT NOT NULL DEFAULT (datetime('now'))
);

INSERT INTO sessions_v1 (id, agent_id, status, thread_id, created_at, updated_at)
SELECT id, container_id, status, thread_id, created_at, updated_at
FROM sessions;

DROP TABLE sessions;
ALTER TABLE sessions_v1 RENAME TO sessions;
CREATE INDEX idx_sessions_agent ON sessions(agent_id);

DROP TABLE audit_logs;
DROP TABLE tasks;
DROP TABLE containers;
DROP TABLE catalog_profiles;
CREATE TABLE skills (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL UNIQUE,
    description TEXT,
    source      TEXT,
    enabled     INTEGER NOT NULL DEFAULT 1,
    created_at  TEXT NOT NULL DEFAULT (datetime('now'))
);
