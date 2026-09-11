-- +goose Up
-- M2-b3：记录容器供给失败的结构化原因，便于 API 展示和周期重试。
ALTER TABLE containers ADD COLUMN failure_reason TEXT;

-- 历史 failed 记录没有原因，按最保守的容器级通用供给失败回填。
UPDATE containers
SET failure_reason = 'provision_failed'
WHERE status = 'failed' AND failure_reason IS NULL;

-- +goose Down
-- SQLite 不支持安全地删除列；开发环境回滚由备份恢复完成。
