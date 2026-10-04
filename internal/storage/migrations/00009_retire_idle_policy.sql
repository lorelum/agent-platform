-- +goose Up
-- Retire automatic idle reclamation; container/session/catalog/audit data remain.
ALTER TABLE containers DROP COLUMN idle_policy_json;

-- +goose Down
-- Schema-only rollback: deleted policies are irrecoverable (all values stay NULL).
-- Production rollback requires a consistent pre-upgrade backup and disabled idle policies.
ALTER TABLE containers ADD COLUMN idle_policy_json TEXT;
