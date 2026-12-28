-- A folded name is unique even when an author types a look-alike. The service removes expired unapproved rows in a
-- write transaction before inserting, so the database constraint decides which simultaneous registration wins.
CREATE TABLE plugin_registrations (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id INTEGER NOT NULL REFERENCES accounts(id),
    name TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 64),
    name_fold TEXT NOT NULL UNIQUE,
    source_url TEXT NOT NULL CHECK (length(source_url) BETWEEN 1 AND 2048),
    folder TEXT NOT NULL CHECK (length(folder) <= 1024),
    license TEXT NOT NULL CHECK (length(license) BETWEEN 1 AND 32),
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    approved_at INTEGER CHECK (approved_at IS NULL OR approved_at >= created_at)
) STRICT;

CREATE INDEX plugin_registrations_account_id ON plugin_registrations(account_id, id);
