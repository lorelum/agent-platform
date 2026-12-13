-- +goose Up
CREATE TABLE lark_configs (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    app_id TEXT NOT NULL UNIQUE,
    brand TEXT NOT NULL CHECK (brand IN ('feishu','lark'))
);
CREATE TABLE container_lark_configs (
    container_id TEXT PRIMARY KEY REFERENCES containers(id) ON DELETE CASCADE,
    config_id TEXT NOT NULL REFERENCES lark_configs(id) ON DELETE RESTRICT
);
CREATE TRIGGER lark_app_identity BEFORE UPDATE OF app_id,brand ON lark_configs
WHEN NEW.app_id != OLD.app_id OR NEW.brand != OLD.brand
BEGIN SELECT RAISE(ABORT, 'Lark application identity is immutable'); END;

-- +goose Down
DROP TRIGGER lark_app_identity;
DROP TABLE container_lark_configs;
DROP TABLE lark_configs;
