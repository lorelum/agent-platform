-- +goose Up
CREATE TABLE public_resources (
 id TEXT PRIMARY KEY,
 kind TEXT NOT NULL CHECK(kind IN ('mcp','plugin','skill','instruction')),
 author_id TEXT NOT NULL REFERENCES accounts(id),
 source_id TEXT NOT NULL,
 plugin TEXT NOT NULL DEFAULT '',
 withdrawn INTEGER NOT NULL DEFAULT 0,
 maintained_by TEXT NOT NULL REFERENCES accounts(id),
 UNIQUE(kind,author_id,source_id,plugin)
);
CREATE TABLE public_versions (
 id TEXT PRIMARY KEY,
 resource_id TEXT NOT NULL REFERENCES public_resources(id),
 version INTEGER NOT NULL CHECK(version>0),
 source_revision INTEGER NOT NULL,
 document TEXT NOT NULL,
 withdrawn INTEGER NOT NULL DEFAULT 0,
 maintained_by TEXT NOT NULL REFERENCES accounts(id),
 published_at TEXT NOT NULL DEFAULT(datetime('now')),
 UNIQUE(resource_id,version)
);
CREATE TABLE public_resource_copies (
 kind TEXT NOT NULL,
 private_id TEXT NOT NULL,
 version_id TEXT NOT NULL REFERENCES public_versions(id),
 owner_id TEXT NOT NULL REFERENCES accounts(id),
 PRIMARY KEY(kind,private_id)
);
CREATE TABLE container_public_plugins (
 container_id TEXT NOT NULL REFERENCES containers(id) ON DELETE CASCADE,
 agent TEXT NOT NULL,
 plugin_id TEXT NOT NULL,
 version_id TEXT NOT NULL REFERENCES public_versions(id),
 result TEXT NOT NULL,
 PRIMARY KEY(container_id,agent,plugin_id)
);

-- +goose Down
DROP TABLE container_public_plugins;
DROP TABLE public_resource_copies;
DROP TABLE public_versions;
DROP TABLE public_resources;
