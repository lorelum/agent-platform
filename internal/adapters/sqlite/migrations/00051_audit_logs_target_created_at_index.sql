-- +goose Up
-- Reverse scans within a target also order by the index's implicit rowid suffix.
CREATE INDEX audit_logs_target_created_at_idx ON audit_logs (target, created_at);

-- +goose Down
DROP INDEX audit_logs_target_created_at_idx;
