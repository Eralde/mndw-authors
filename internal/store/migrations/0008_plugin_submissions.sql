-- A version an author submitted: the tag, the address, folder and license as they were registered at that moment, and
-- the build job that does the work. The job says where the build is and how it ended; the submission keeps only what
-- the job cannot know: who asked, in which language the letters go, and its own end. `outcome` is empty while the
-- submission is open, `failed` once its job failed, `canceled` when the author canceled it (the code owns the values, so
-- a later step adds one without a new table). A plugin has at most one
-- open submission: the unique index decides when two requests come at the same moment.
-- A registration that is given back or expires leaves its closed submissions behind with no registration: nobody can
-- open them any more. A registration with an open submission is never removed.
CREATE TABLE plugin_submissions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id INTEGER NOT NULL REFERENCES accounts(id),
    registration_id INTEGER REFERENCES plugin_registrations(id) ON DELETE SET NULL,
    plugin_name TEXT NOT NULL CHECK (length(plugin_name) BETWEEN 1 AND 64),
    source_url TEXT NOT NULL CHECK (length(source_url) BETWEEN 1 AND 2048),
    folder TEXT NOT NULL CHECK (length(folder) <= 1024),
    license TEXT NOT NULL CHECK (length(license) BETWEEN 1 AND 32),
    tag TEXT NOT NULL CHECK (length(tag) BETWEEN 1 AND 128),
    lang TEXT NOT NULL CHECK (length(lang) BETWEEN 2 AND 8),
    job_id INTEGER NOT NULL UNIQUE REFERENCES build_jobs(id),
    created_at INTEGER NOT NULL,
    outcome TEXT CHECK (outcome IS NULL OR length(outcome) BETWEEN 1 AND 32),
    closed_at INTEGER,
    CHECK ((outcome IS NULL) = (closed_at IS NULL))
) STRICT;

CREATE UNIQUE INDEX plugin_submissions_open ON plugin_submissions(registration_id) WHERE outcome IS NULL;

CREATE INDEX plugin_submissions_account ON plugin_submissions(account_id, id);

CREATE INDEX plugin_submissions_registration ON plugin_submissions(registration_id, id);
