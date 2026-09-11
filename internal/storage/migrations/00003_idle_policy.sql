-- +goose Up
-- idle policy 是 container 生命周期期望态的独立字段，不混入 config_json。
ALTER TABLE containers ADD COLUMN idle_policy_json TEXT;

-- +goose Down
-- 开发环境回滚；生产回滚按备份/快照恢复。
ALTER TABLE containers DROP COLUMN idle_policy_json;
