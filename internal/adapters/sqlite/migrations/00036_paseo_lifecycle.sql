-- +goose Up
CREATE TABLE paseo_epochs (epoch INTEGER PRIMARY KEY CHECK (epoch > 0));
INSERT INTO paseo_epochs (epoch) VALUES (1);

ALTER TABLE containers ADD COLUMN paseo_revision INTEGER NOT NULL DEFAULT 1;
-- +goose StatementBegin
CREATE TRIGGER containers_paseo_revision AFTER UPDATE OF status ON containers
WHEN NEW.status <> OLD.status
BEGIN
    UPDATE containers SET paseo_revision = OLD.paseo_revision + 1 WHERE id = OLD.id;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER containers_paseo_revision;
ALTER TABLE containers DROP COLUMN paseo_revision;
DROP TABLE paseo_epochs;
