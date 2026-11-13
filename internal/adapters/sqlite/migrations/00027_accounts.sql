-- +goose Up
CREATE TABLE accounts (
 id TEXT PRIMARY KEY,
 username TEXT NOT NULL UNIQUE,
 password_hash TEXT NOT NULL,
 admin INTEGER NOT NULL CHECK (admin IN (0,1)),
 enabled INTEGER NOT NULL CHECK (enabled IN (0,1)),
 credential_revision INTEGER NOT NULL CHECK (credential_revision > 0)
);
CREATE UNIQUE INDEX accounts_single_admin ON accounts(admin) WHERE admin = 1;

CREATE TABLE account_administrator (
 singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
 account_id TEXT NOT NULL UNIQUE REFERENCES accounts(id)
);
-- +goose Down
DROP TABLE account_administrator;
DROP TABLE accounts;
