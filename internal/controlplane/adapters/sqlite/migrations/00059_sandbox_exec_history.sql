-- +goose Up
CREATE INDEX idx_sandbox_exec_history ON sandbox_execs(sandbox_id, created_at, exec_id);

-- +goose Down
DROP INDEX idx_sandbox_exec_history;
