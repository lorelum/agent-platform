-- +goose Up
-- 存量 deleting 墓碑一次性清除（ADR 0013：purge 真删行，deleting 降为瞬态）。
-- 墓碑终态语义下集群对象当年已确认删净，直接删行安全；sessions 为 FK 子行先删。
DELETE FROM sessions WHERE container_id IN (SELECT id FROM containers WHERE status = 'deleting');
DELETE FROM containers WHERE status = 'deleting';

-- +goose Down
-- 不可逆：真删行无法恢复；回退按升级前 DB 快照恢复。
