-- email is where letters go (trimmed, domain in lower case, local part as typed); email_key is the whole address in
-- lower case, the form in which addresses are compared and must be unique.
-- display_name_key is the folded display name, unique among all accounts.
-- author_id is public and never changes.
-- A deleted account keeps its row, its author ID and its display name (published plugins name them) and loses its
-- address and password hash: email, email_key and password_hash are then all NULL, and the row is no account for
-- login, sessions or sign-up. AUTOINCREMENT: the id of a deleted account is never given to somebody else.
-- An account exists only once its address has been confirmed: it is created on the page behind the link.
-- Times are microseconds since the Unix epoch.
CREATE TABLE accounts (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    email TEXT,
    email_key TEXT UNIQUE,
    display_name TEXT NOT NULL,
    display_name_key TEXT NOT NULL UNIQUE,
    author_id TEXT NOT NULL UNIQUE
        CHECK (length(author_id) BETWEEN 1 AND 64 AND author_id GLOB '[a-z0-9]*' AND author_id NOT GLOB '*[^a-z0-9-]*'),
    password_hash TEXT,
    is_admin INTEGER NOT NULL DEFAULT 0 CHECK (is_admin IN (0, 1)),
    created_at INTEGER NOT NULL,
    CHECK ((email IS NULL) = (email_key IS NULL) AND (email IS NULL) = (password_hash IS NULL))
) STRICT;

-- One row for every letter sent after a sign-up, also for an address that already has an account (that letter holds
-- no link; the row is the same write and is never usable). token_hash is the SHA-256 of the 32-byte token in the
-- link. Several links of one address live side by side until they expire: a stranger who types an address must not
-- be able to cancel the link its owner holds. Creating the account deletes all links of its address.
CREATE TABLE signup_links (
    token_hash BLOB PRIMARY KEY CHECK (length(token_hash) = 32),
    email TEXT NOT NULL,
    email_key TEXT NOT NULL,
    expires_at INTEGER NOT NULL
) STRICT;

CREATE INDEX signup_links_email_key ON signup_links(email_key);
CREATE INDEX signup_links_expires_at ON signup_links(expires_at);

-- token_hash is the SHA-256 of the session id in the cookie. last_seen_at is refreshed at most once an hour.
CREATE TABLE sessions (
    token_hash BLOB PRIMARY KEY CHECK (length(token_hash) = 32),
    account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    csrf_token TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    last_seen_at INTEGER NOT NULL
) STRICT;

CREATE INDEX sessions_account_id ON sessions(account_id);
