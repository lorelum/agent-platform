-- +goose Up
ALTER TABLE containers ADD COLUMN catalog_snapshot_json TEXT;
ALTER TABLE containers ADD COLUMN disabled_release INTEGER NOT NULL DEFAULT 0 CHECK(disabled_release IN (0,1));

-- +goose Down
ALTER TABLE containers DROP COLUMN disabled_release;
ALTER TABLE containers DROP COLUMN catalog_snapshot_json;
