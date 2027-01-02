-- +goose Up
CREATE TABLE sandbox_daemon (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    revision INTEGER NOT NULL CHECK (revision >= 1),
    image_digest TEXT NOT NULL
);

CREATE TABLE sandbox_templates (
    name TEXT PRIMARY KEY NOT NULL,
    revision INTEGER NOT NULL CHECK (revision >= 1),
    enabled INTEGER NOT NULL CHECK (enabled IN (0, 1)),
    platform TEXT NOT NULL,
    image_digest TEXT NOT NULL,
    uid INTEGER NOT NULL CHECK (uid > 0),
    gid INTEGER NOT NULL CHECK (gid > 0),
    default_workdir TEXT NOT NULL,
    default_network TEXT NOT NULL,
    resource_profile TEXT NOT NULL,
    default_env_json TEXT NOT NULL
);

-- +goose Down
DROP TABLE sandbox_templates;
DROP TABLE sandbox_daemon;
