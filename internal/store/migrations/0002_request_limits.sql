-- One row for every rule and key that has counted something. A window starts with the first counted attempt and has
-- a fixed length; when it ends the row is deleted and the next attempt starts a new one. key holds what the rule
-- counts by (an address in lower case, a client address, both, or "-" for the whole service) and is kept until the
-- window ends, 24 hours at most. logged is 1 once a refusal in this window was written to the log, so the log
-- names a rule once per window and key, also across a restart. Times are microseconds since the Unix epoch.
CREATE TABLE request_limits (
    rule TEXT NOT NULL,
    key TEXT NOT NULL,
    count INTEGER NOT NULL CHECK (count >= 0),
    window_ends_at INTEGER NOT NULL,
    logged INTEGER NOT NULL DEFAULT 0 CHECK (logged IN (0, 1)),
    PRIMARY KEY (rule, key)
) STRICT, WITHOUT ROWID;

CREATE INDEX request_limits_window_ends_at ON request_limits(window_ends_at);
