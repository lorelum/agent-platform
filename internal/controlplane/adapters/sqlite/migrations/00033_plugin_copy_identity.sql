-- +goose Up
DROP INDEX plugin_sources_agent_url;
CREATE UNIQUE INDEX plugin_sources_agent_url
ON plugin_sources(COALESCE(owner_user_id,''), agent, lower(json_extract(document,'$.url')))
WHERE id NOT GLOB 'copy-*';

-- +goose Down
-- Downgrade refuses if independent copies would violate the old constraint.
DROP INDEX plugin_sources_agent_url;
CREATE UNIQUE INDEX plugin_sources_agent_url
ON plugin_sources(COALESCE(owner_user_id,''), agent, lower(json_extract(document,'$.url')));
