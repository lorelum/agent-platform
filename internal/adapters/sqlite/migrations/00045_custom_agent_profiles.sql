-- +goose Up
ALTER TABLE containers ADD COLUMN custom_enabled INTEGER NOT NULL DEFAULT 0 CHECK(custom_enabled IN (0,1));
ALTER TABLE agent_run_definitions ADD COLUMN runtime_version TEXT NOT NULL DEFAULT '';
ALTER TABLE agent_run_definitions ADD COLUMN profile_name TEXT NOT NULL DEFAULT '';
ALTER TABLE agent_run_definitions ADD COLUMN official_version TEXT NOT NULL DEFAULT '';
ALTER TABLE agent_runs ADD COLUMN observed_runtime_version TEXT NOT NULL DEFAULT '';

CREATE TABLE custom_agent_assignments (
    worker_id TEXT NOT NULL REFERENCES containers(id) ON DELETE CASCADE,
    definition_id TEXT NOT NULL,
    PRIMARY KEY (worker_id, definition_id)
) WITHOUT ROWID;

-- A combined Worker may include OMP even if its primary framework is Codex.
UPDATE containers SET custom_enabled=1
WHERE owner_user_id IS NOT NULL AND (framework='omp' OR
    CASE WHEN json_valid(k8s_refs_json) THEN json_type(k8s_refs_json,'$.combination.agents.omp')='object' END);
INSERT INTO custom_agent_assignments(worker_id,definition_id)
SELECT DISTINCT c.id,d.definition_id FROM containers c
JOIN agent_run_definitions d ON d.owner_user_id=c.owner_user_id WHERE c.custom_enabled=1;

-- +goose Down
-- A downgrade would silently widen per-Worker access to all account definitions.
CREATE TEMP TABLE restore_pre_492_backup_to_downgrade (required INTEGER CHECK(required=0));
INSERT INTO restore_pre_492_backup_to_downgrade VALUES (1);
