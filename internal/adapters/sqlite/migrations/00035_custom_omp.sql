-- +goose Up
CREATE TABLE custom_omp_versions (
    config_id TEXT NOT NULL,
    revision INTEGER NOT NULL,
    bundle TEXT NOT NULL,
    PRIMARY KEY (config_id, revision)
);
CREATE TABLE custom_omp_grants (
    container_id TEXT NOT NULL REFERENCES containers(id) ON DELETE CASCADE,
    config_id TEXT NOT NULL,
    revision INTEGER NOT NULL,
    PRIMARY KEY (container_id, config_id, revision),
    FOREIGN KEY (config_id, revision) REFERENCES custom_omp_versions(config_id, revision)
);

-- +goose Down
DROP TABLE custom_omp_grants;
DROP TABLE custom_omp_versions;
