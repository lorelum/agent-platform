-- +goose Up
-- Keep stable account IDs and worker selections. Never relabel a PAT as OAuth.
-- Only the new Secret name can be projected after this one-way supply cutover.
UPDATE github_configs SET secret_name = id || '-oauth';

-- +goose Down
-- Reference-only rollback does not restore a retired credential or revoke OAuth.
-- Production rollback requires the pre-cutover DB and an explicit credential plan.
UPDATE github_configs SET secret_name = id || '-pat';
