-- +goose Up
CREATE INDEX agent_runs_history ON agent_runs(owner_user_id,accepted_at DESC,id DESC);

-- +goose Down
DROP INDEX agent_runs_history;
