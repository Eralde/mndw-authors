-- The archives a finished build left. A job names the plugin and version the builder read from the manifest of the
-- snapshot, and each archive is a file in the job's folder named by its target, never by anything the build wrote.
-- Only the size and the SHA-256 are kept here: the service does not open an archive. An older finished job has no
-- archive rows and an empty name.
ALTER TABLE build_jobs ADD COLUMN plugin_name TEXT NOT NULL DEFAULT '' CHECK (length(plugin_name) <= 64);

ALTER TABLE build_jobs ADD COLUMN plugin_version TEXT NOT NULL DEFAULT '' CHECK (length(plugin_version) <= 64);

CREATE TABLE build_archives (
    job_id INTEGER NOT NULL REFERENCES build_jobs(id) ON DELETE CASCADE,
    -- Empty for a plugin without a backend.
    target TEXT NOT NULL CHECK (target IN ('', 'aarch64', 'mips', 'mipsel')),
    size INTEGER NOT NULL CHECK (size > 0),
    sha256 TEXT NOT NULL CHECK (length(sha256) = 64),
    PRIMARY KEY (job_id, target)
) STRICT, WITHOUT ROWID;
