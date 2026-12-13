-- +goose Up
CREATE INDEX executions_pending_cleanup_idx ON executions (created_at) WHERE resources_cleaned = 0;

-- +goose Down
DROP INDEX executions_pending_cleanup_idx;
