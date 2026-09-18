-- +goose Up
-- #146：profile 与预置上游组的引用式绑定（ADR 0010）。纯新增可空列、零回填——
-- NULL = 未关联（行为与 v1 一致）；非空 = 引用网关 Secret 的预置组 upstream-<alias>-*。
ALTER TABLE catalog_profiles ADD COLUMN upstream_alias TEXT;

-- +goose Down
-- SQLite 不支持安全地删除列；开发环境回滚由备份恢复完成。
