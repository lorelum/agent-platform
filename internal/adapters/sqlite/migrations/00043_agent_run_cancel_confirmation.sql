-- +goose Up
ALTER TABLE agent_runs ADD COLUMN cancel_confirmed INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE agent_runs DROP COLUMN cancel_confirmed;
