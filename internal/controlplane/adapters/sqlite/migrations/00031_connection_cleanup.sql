-- +goose Up
-- Keep only authorization facts after source removal: Secret deletion can fail
-- after the row must disappear to stop new worker acceptance.
CREATE TABLE connection_cleanup (
    source_table TEXT NOT NULL,
    source_id TEXT NOT NULL,
    owner_user_id TEXT REFERENCES accounts(id),
    PRIMARY KEY (source_table, source_id)
);

-- +goose StatementBegin
CREATE TRIGGER github_cleanup_owner AFTER DELETE ON github_configs BEGIN
    INSERT INTO connection_cleanup VALUES ('github_configs', OLD.id, OLD.owner_user_id);
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER lark_cleanup_owner AFTER DELETE ON lark_configs BEGIN
    INSERT INTO connection_cleanup VALUES ('lark_configs', OLD.id, OLD.owner_user_id);
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER mcp_cleanup_owner AFTER DELETE ON mcp_sources BEGIN
    INSERT INTO connection_cleanup VALUES ('mcp_sources', OLD.id, OLD.owner_user_id);
END;
-- +goose StatementEnd

-- Deleted IDs cannot be reassigned while old cleanup requests remain valid.
-- +goose StatementBegin
CREATE TRIGGER github_cleanup_no_reuse BEFORE INSERT ON github_configs
WHEN EXISTS (SELECT 1 FROM connection_cleanup WHERE source_table='github_configs' AND source_id=NEW.id) BEGIN
    SELECT RAISE(ABORT, 'deleted connection ID');
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER lark_cleanup_no_reuse BEFORE INSERT ON lark_configs
WHEN EXISTS (SELECT 1 FROM connection_cleanup WHERE source_table='lark_configs' AND source_id=NEW.id) BEGIN
    SELECT RAISE(ABORT, 'deleted connection ID');
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER mcp_cleanup_no_reuse BEFORE INSERT ON mcp_sources
WHEN EXISTS (SELECT 1 FROM connection_cleanup WHERE source_table='mcp_sources' AND source_id=NEW.id) BEGIN
    SELECT RAISE(ABORT, 'deleted connection ID');
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER mcp_cleanup_no_reuse;
DROP TRIGGER lark_cleanup_no_reuse;
DROP TRIGGER github_cleanup_no_reuse;
DROP TRIGGER mcp_cleanup_owner;
DROP TRIGGER lark_cleanup_owner;
DROP TRIGGER github_cleanup_owner;
DROP TABLE connection_cleanup;
