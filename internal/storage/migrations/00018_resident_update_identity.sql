-- +goose Up
-- NULL means the original selection cannot be proved; empty means no selection.
ALTER TABLE resident_updates ADD COLUMN request_omp_config_id TEXT;
-- Selecting OMP always adds it to the accepted target. A Codex-only target
-- therefore proves an omitted selection without consulting mutable state.
UPDATE resident_updates
SET request_omp_config_id = ''
WHERE json_type(target_json, '$.combination.agents') = 'object'
  AND json_type(target_json, '$.combination.agents.omp') IS NULL;

-- +goose Down
ALTER TABLE resident_updates DROP COLUMN request_omp_config_id;
