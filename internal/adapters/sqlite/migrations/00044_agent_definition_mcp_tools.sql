-- +goose Up
ALTER TABLE agent_run_definitions ADD COLUMN mcp_tools TEXT NOT NULL DEFAULT '[]';

-- +goose Down
ALTER TABLE agent_run_definitions DROP COLUMN mcp_tools;
