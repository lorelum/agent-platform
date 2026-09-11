-- +goose Up
-- M2-b2：为容器创建保存持久化幂等关系；空值表示请求未提供 Idempotency-Key。
ALTER TABLE containers ADD COLUMN idempotency_key TEXT;
ALTER TABLE containers ADD COLUMN create_request_hash TEXT;
CREATE UNIQUE INDEX idx_containers_idempotency_key
    ON containers(idempotency_key) WHERE idempotency_key IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS idx_containers_idempotency_key;
-- SQLite 不支持安全地删除列；开发环境回滚由备份恢复完成。
