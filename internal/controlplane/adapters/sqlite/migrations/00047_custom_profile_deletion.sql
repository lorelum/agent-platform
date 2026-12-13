-- +goose Up
CREATE TABLE custom_agent_profile_deletions (
    owner_user_id TEXT NOT NULL REFERENCES accounts(id),
    definition_id TEXT NOT NULL,
    PRIMARY KEY (owner_user_id, definition_id)
) WITHOUT ROWID;

-- +goose Down
-- Removing deletion markers would restore removed profiles.
CREATE TEMP TABLE restore_pre_profile_deletion_backup (required INTEGER CHECK(required=0));
INSERT INTO restore_pre_profile_deletion_backup VALUES (1);
