-- One row for every password-reset request, also for an address that no account uses (account_id is NULL then:
-- the row is the same write and is never usable, and it holds nothing about the address). token_hash is the SHA-256
-- of the 32-byte token in the link. Several links of one account live side by side until they expire (one hour); using
-- one deletes them all. A deleted account keeps its row but loses its address (see 0001), and a link joined to such a
-- row is dead. Times are microseconds since the Unix epoch.
CREATE TABLE reset_links (
    token_hash BLOB PRIMARY KEY CHECK (length(token_hash) = 32),
    account_id INTEGER REFERENCES accounts(id) ON DELETE CASCADE,
    expires_at INTEGER NOT NULL
) STRICT;

CREATE INDEX reset_links_account_id ON reset_links(account_id);
CREATE INDEX reset_links_expires_at ON reset_links(expires_at);
