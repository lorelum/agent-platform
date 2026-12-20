-- +goose Up
-- NULL identifies a historical receipt, not evidence of a busy check.
ALTER TABLE resident_updates ADD COLUMN mode TEXT CHECK (mode IN ('reject_if_busy','force'));
ALTER TABLE resident_updates ADD COLUMN actor_user_id TEXT;
ALTER TABLE resident_updates ADD COLUMN active_run_count INTEGER CHECK (active_run_count >= 0);

-- +goose Down
ALTER TABLE resident_updates DROP COLUMN active_run_count;
ALTER TABLE resident_updates DROP COLUMN actor_user_id;
ALTER TABLE resident_updates DROP COLUMN mode;
