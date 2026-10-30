-- +goose Up
-- tasks 无生产消费者（#210）。仅空表自动退役；非空时阻止启动，
-- 由操作者先备份并确认数据用途/处置，再显式清空 tasks 后重试。
-- CHECK 与 DROP 位于 goose 同一事务，不会部分删除或推进迁移版本。
CREATE TEMP TABLE retire_tasks_guard (
    row_count INTEGER CONSTRAINT tasks_nonempty_requires_explicit_disposition CHECK (row_count = 0)
);
INSERT INTO retire_tasks_guard SELECT count(*) FROM tasks;
DROP TABLE retire_tasks_guard;
DROP TABLE tasks;

-- +goose Down
-- 仅恢复旧 schema，不恢复已确认清除的数据；taskqueue 独立表不受影响。
CREATE TABLE tasks (
    id           TEXT PRIMARY KEY,
    status       TEXT NOT NULL,
    payload_json TEXT,
    created_at   TEXT NOT NULL DEFAULT (datetime('now')),
    updated_at   TEXT NOT NULL DEFAULT (datetime('now'))
);
