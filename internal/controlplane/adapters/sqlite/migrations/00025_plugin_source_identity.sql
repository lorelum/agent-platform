-- +goose Up
CREATE UNIQUE INDEX plugin_sources_agent_url
    ON plugin_sources(agent, lower(json_extract(document, '$.url')));

-- +goose Down
DROP INDEX plugin_sources_agent_url;
