-- +goose Up
-- Image desired state belongs to the control-plane DB, not deployment env.
-- Bootstrap explicitly from the previous effective image; never seed a release tag.
CREATE TABLE framework_images (
    framework TEXT PRIMARY KEY NOT NULL,
    repository TEXT NOT NULL,
    tag TEXT NOT NULL,
    updated_at TEXT NOT NULL DEFAULT (datetime('now'))
);

-- +goose Down
DROP TABLE framework_images;
