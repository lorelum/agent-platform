-- +goose Up
ALTER TABLE sandboxes ADD COLUMN gateway_policy_fingerprint TEXT;
ALTER TABLE sandboxes ADD COLUMN gateway_auth_op TEXT NOT NULL DEFAULT 'never_started' CHECK (gateway_auth_op IN ('never_started','unknown','succeeded','rejected'));
ALTER TABLE sandboxes ADD COLUMN gateway_instance_id TEXT;
ALTER TABLE sandboxes ADD COLUMN gateway_token_sha256 TEXT;
ALTER TABLE sandboxes ADD COLUMN gateway_auth_cleaned INTEGER NOT NULL DEFAULT 1 CHECK (gateway_auth_cleaned IN (0, 1));

-- +goose Down
ALTER TABLE sandboxes DROP COLUMN gateway_auth_cleaned;
ALTER TABLE sandboxes DROP COLUMN gateway_token_sha256;
ALTER TABLE sandboxes DROP COLUMN gateway_instance_id;
ALTER TABLE sandboxes DROP COLUMN gateway_auth_op;
ALTER TABLE sandboxes DROP COLUMN gateway_policy_fingerprint;
