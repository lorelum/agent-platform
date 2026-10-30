-- +goose Up
CREATE TABLE instructions (
 id TEXT PRIMARY KEY, name TEXT NOT NULL, agent TEXT NOT NULL CHECK(agent IN ('codex','omp')),
 revision INTEGER NOT NULL, content TEXT NOT NULL
);
CREATE TABLE container_instructions (
 container_id TEXT NOT NULL REFERENCES containers(id) ON DELETE CASCADE,
 agent TEXT NOT NULL, revision INTEGER NOT NULL, state_json TEXT NOT NULL,
 PRIMARY KEY(container_id,agent)
);
-- +goose Down
DROP TABLE container_instructions;
DROP TABLE instructions;
