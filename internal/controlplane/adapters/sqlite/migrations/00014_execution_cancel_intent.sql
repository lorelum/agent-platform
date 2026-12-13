-- +goose Up
ALTER TABLE executions ADD COLUMN cancel_requested_at TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE executions DROP COLUMN cancel_requested_at;
