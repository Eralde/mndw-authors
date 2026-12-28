-- The queue of build jobs. A job names a repository address, a tag and a folder; the commit is recorded by the
-- builder and never changes within one attempt. A job holds no account: the submission that refers to it (and is
-- exported with its account) is the owner of that link. Files of a job (snapshot, patch, log) live in a folder named
-- by the job's number, never by anything an author or the builder wrote.
CREATE TABLE build_jobs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    state TEXT NOT NULL CHECK (state IN ('queued', 'running', 'succeeded', 'failed')),
    source_url TEXT NOT NULL CHECK (length(source_url) BETWEEN 1 AND 2048),
    tag TEXT NOT NULL CHECK (length(tag) BETWEEN 1 AND 128),
    folder TEXT NOT NULL CHECK (length(folder) <= 1024),
    previous_job_id INTEGER REFERENCES build_jobs(id),
    created_at INTEGER NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    -- Only the SHA-256 of the lease is kept; the builder holds the value.
    lease_hash TEXT CHECK (lease_hash IS NULL OR length(lease_hash) = 64),
    lease_expires_at INTEGER,
    attempt_started_at INTEGER,
    finished_at INTEGER,
    stage TEXT NOT NULL DEFAULT '' CHECK (length(stage) <= 32),
    commit_sha TEXT NOT NULL DEFAULT '' CHECK (commit_sha = '' OR length(commit_sha) = 40),
    error_code TEXT NOT NULL DEFAULT '' CHECK (length(error_code) <= 40),
    log_size INTEGER NOT NULL DEFAULT 0 CHECK (log_size >= 0),
    log_truncated INTEGER NOT NULL DEFAULT 0 CHECK (log_truncated IN (0, 1)),
    snapshot_size INTEGER NOT NULL DEFAULT 0 CHECK (snapshot_size >= 0),
    snapshot_sha256 TEXT NOT NULL DEFAULT '' CHECK (snapshot_sha256 = '' OR length(snapshot_sha256) = 64),
    diffed INTEGER NOT NULL DEFAULT 0 CHECK (diffed IN (0, 1)),
    patch_size INTEGER NOT NULL DEFAULT 0 CHECK (patch_size >= 0),
    patch_truncated INTEGER NOT NULL DEFAULT 0 CHECK (patch_truncated IN (0, 1)),
    lock_size INTEGER NOT NULL DEFAULT 0 CHECK (lock_size >= 0),
    lock_truncated INTEGER NOT NULL DEFAULT 0 CHECK (lock_truncated IN (0, 1))
) STRICT;

CREATE INDEX build_jobs_state ON build_jobs(state, id);
