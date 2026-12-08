-- +goose Up
ALTER TABLE agent_run_definitions ADD COLUMN skills TEXT NOT NULL DEFAULT '{}';

-- +goose Down
ALTER TABLE agent_run_definitions DROP COLUMN skills;
