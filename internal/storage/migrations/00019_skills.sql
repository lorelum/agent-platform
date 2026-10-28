-- +goose Up
CREATE TABLE skills (
 id TEXT PRIMARY KEY, name TEXT NOT NULL, directory TEXT NOT NULL,
 revision INTEGER NOT NULL, digest TEXT NOT NULL, source_json TEXT NOT NULL,
 content BLOB NOT NULL
);
CREATE TABLE skill_templates (
 id TEXT PRIMARY KEY, name TEXT NOT NULL, revision INTEGER NOT NULL, members_json TEXT NOT NULL
);
CREATE TABLE container_skills (
 container_id TEXT PRIMARY KEY REFERENCES containers(id) ON DELETE CASCADE,
 revision INTEGER NOT NULL, state_json TEXT NOT NULL
);
-- +goose Down
DROP TABLE container_skills;
DROP TABLE skill_templates;
DROP TABLE skills;
