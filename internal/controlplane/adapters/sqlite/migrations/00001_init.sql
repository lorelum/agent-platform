-- +goose Up
-- 控制面元数据表 v1（ADR 0001 P1 storage 最小集）
-- 只存控制面元数据（读多写少）；真实 agent 状态在 k8s（Pod 是 source of truth）；
-- 任务队列不在此（taskqueue P3 接口化 + river 评估，独立实现）。

-- agents：控制面登记的 agent 实例元数据
CREATE TABLE agents (
    id          TEXT PRIMARY KEY,             -- 控制面 agent id（UUID）
    name        TEXT NOT NULL,                -- 展示名（如 codex-worker-1）
    framework   TEXT NOT NULL,                -- codex / opencode / pi
    status      TEXT NOT NULL DEFAULT 'created', -- created|running|stopped|recycled
    k8s_worker  TEXT,                         -- 关联 worker deployment（如 codex-worker-1）
    created_at  TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at  TEXT NOT NULL DEFAULT (datetime('now'))
);

-- sessions：控制面工作单元（Session 聚合的持久化面，ADR 0001 锚点）
-- 一个 session = 起容器 → 跑 agent → 收结果；聚合 lifecycle/interaction/taskqueue
CREATE TABLE sessions (
    id          TEXT PRIMARY KEY,
    agent_id    TEXT NOT NULL REFERENCES agents(id),
    status      TEXT NOT NULL DEFAULT 'pending', -- pending|running|completed|failed|canceled
    thread_id   TEXT,                          -- codex thread id（有则关联）
    created_at  TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at  TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE INDEX idx_sessions_agent ON sessions(agent_id);

-- skills：skillhub 元数据占位（V2 落地，先建表保 schema 稳定）
CREATE TABLE skills (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL UNIQUE,
    description TEXT,
    source      TEXT,                          -- pack/registry 来源
    enabled     INTEGER NOT NULL DEFAULT 1,
    created_at  TEXT NOT NULL DEFAULT (datetime('now'))
);

-- +goose Down
DROP TABLE IF EXISTS skills;
DROP TABLE IF EXISTS sessions;
DROP TABLE IF EXISTS agents;
