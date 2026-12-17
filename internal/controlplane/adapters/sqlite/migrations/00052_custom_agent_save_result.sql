-- +goose Up
ALTER TABLE agent_runs RENAME COLUMN report TO result;
ALTER TABLE agent_event_rules RENAME COLUMN requires_report TO requires_result;
ALTER TABLE agent_schedules RENAME COLUMN requires_report TO requires_result;

-- Keep historical agent_run_definitions rows and their content_id digests immutable.
UPDATE agent_triggers
SET receipt = json_set(
    json_remove(receipt, '$.requiresReport'),
    '$.requiresResult',
    CASE WHEN json_extract(receipt, '$.requiresReport') THEN json('true') ELSE json('false') END
)
WHERE json_valid(receipt) AND json_type(receipt, '$.requiresReport') IS NOT NULL;

UPDATE agent_triggers
SET receipt = json_set(receipt, '$.reason', 'result_policy_unavailable')
WHERE json_valid(receipt) AND json_extract(receipt, '$.reason') = 'report_policy_unavailable';

UPDATE agent_runs SET failure = 'worker_save_result_unavailable' WHERE failure = 'worker_save_report_unavailable';
UPDATE agent_runs SET failure = 'save_result_approval_required_before_prompt' WHERE failure = 'save_report_approval_required_before_prompt';

-- +goose Down
UPDATE agent_runs SET failure = 'save_report_approval_required_before_prompt' WHERE failure = 'save_result_approval_required_before_prompt';
UPDATE agent_runs SET failure = 'worker_save_report_unavailable' WHERE failure = 'worker_save_result_unavailable';

UPDATE agent_triggers
SET receipt = json_set(receipt, '$.reason', 'report_policy_unavailable')
WHERE json_valid(receipt) AND json_extract(receipt, '$.reason') = 'result_policy_unavailable';

UPDATE agent_triggers
SET receipt = json_set(
    json_remove(receipt, '$.requiresResult'),
    '$.requiresReport',
    CASE WHEN json_extract(receipt, '$.requiresResult') THEN json('true') ELSE json('false') END
)
WHERE json_valid(receipt) AND json_type(receipt, '$.requiresResult') IS NOT NULL;

ALTER TABLE agent_schedules RENAME COLUMN requires_result TO requires_report;
ALTER TABLE agent_event_rules RENAME COLUMN requires_result TO requires_report;
ALTER TABLE agent_runs RENAME COLUMN result TO report;
