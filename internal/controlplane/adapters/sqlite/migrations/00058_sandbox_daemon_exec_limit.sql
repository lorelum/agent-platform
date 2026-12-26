-- +goose Up
ALTER TABLE sandboxes ADD COLUMN daemon_exec_max_timeout_seconds INTEGER NOT NULL DEFAULT 3600
    CHECK (daemon_exec_max_timeout_seconds BETWEEN 3600 AND 25200);

-- +goose Down
ALTER TABLE sandboxes DROP COLUMN daemon_exec_max_timeout_seconds;
