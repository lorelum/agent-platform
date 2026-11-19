-- +goose Up
ALTER TABLE skills ADD COLUMN public_copy_version TEXT REFERENCES public_versions(id);
ALTER TABLE instructions ADD COLUMN public_copy_version TEXT REFERENCES public_versions(id);
ALTER TABLE plugin_sources ADD COLUMN public_copy_version TEXT REFERENCES public_versions(id);
ALTER TABLE mcp_sources ADD COLUMN public_copy_version TEXT REFERENCES public_versions(id);
UPDATE skills SET public_copy_version=json_extract(source_json,'$.publicationId')
WHERE json_valid(source_json) AND json_extract(source_json,'$.kind')='public'
  AND json_extract(source_json,'$.publicationId') IN (
    SELECT v.id FROM public_versions v JOIN public_resources r ON r.id=v.resource_id WHERE r.kind='skill');

-- +goose Down
ALTER TABLE mcp_sources DROP COLUMN public_copy_version;
ALTER TABLE plugin_sources DROP COLUMN public_copy_version;
ALTER TABLE instructions DROP COLUMN public_copy_version;
ALTER TABLE skills DROP COLUMN public_copy_version;
