-- +goose Up
ALTER TABLE agent_runs RENAME COLUMN report TO result;
ALTER TABLE agent_event_rules RENAME COLUMN requires_report TO requires_result;
ALTER TABLE agent_schedules RENAME COLUMN requires_report TO requires_result;

UPDATE agent_run_definitions
SET tools = COALESCE((
    SELECT json_group_array(CASE WHEN value = 'save_report' THEN 'save_result' ELSE value END)
    FROM json_each(tools)
), '[]')
WHERE EXISTS (SELECT 1 FROM json_each(tools) WHERE value = 'save_report');

UPDATE agent_run_definitions
SET tool_policies = COALESCE((
    SELECT json_group_object(CASE WHEN key = 'save_report' THEN 'save_result' ELSE key END, value)
    FROM json_each(tool_policies)
), '{}')
WHERE EXISTS (SELECT 1 FROM json_each(tool_policies) WHERE key = 'save_report');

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

UPDATE agent_run_definitions
SET tool_policies = COALESCE((
    SELECT json_group_object(CASE WHEN key = 'save_result' THEN 'save_report' ELSE key END, value)
    FROM json_each(tool_policies)
), '{}')
WHERE EXISTS (SELECT 1 FROM json_each(tool_policies) WHERE key = 'save_result');

UPDATE agent_run_definitions
SET tools = COALESCE((
    SELECT json_group_array(CASE WHEN value = 'save_result' THEN 'save_report' ELSE value END)
    FROM json_each(tools)
), '[]')
WHERE EXISTS (SELECT 1 FROM json_each(tools) WHERE value = 'save_result');

ALTER TABLE agent_schedules RENAME COLUMN requires_result TO requires_report;
ALTER TABLE agent_event_rules RENAME COLUMN requires_result TO requires_report;
ALTER TABLE agent_runs RENAME COLUMN result TO report;
