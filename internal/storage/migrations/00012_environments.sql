-- +goose Up
CREATE TABLE environments (
    name TEXT PRIMARY KEY NOT NULL,
    image TEXT NOT NULL,
    dependencies TEXT NOT NULL,
    updated_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE environment_admissions (
    image TEXT NOT NULL,
    runtime_image TEXT NOT NULL,
    passed INTEGER NOT NULL CHECK (passed IN (0, 1)),
    reason TEXT NOT NULL,
    checked_at TEXT NOT NULL DEFAULT (datetime('now')),
    PRIMARY KEY (image, runtime_image)
);

-- +goose Down
DROP TABLE environment_admissions;
DROP TABLE environments;
